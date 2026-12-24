package mailbox

// 内置 Outlook / Hotmail 直连取件（decisions MB-3）：
// 优先走微软官方 Graph API（OAuth2 refresh_token，不传冲突的 Mail.Read scope，直接沿用卡密原始授权），
// Graph 不可用或权限不足时自动回退到 IMAP4rev1 + TLS + XOAUTH2（outlook.office365.com:993）。
// 所有网络请求（含令牌刷新、Graph、IMAP）一律复用调用方传入的 *http.Client / DialContext，
// 保证代理实例走它自己的探测通道，绝不回落直连（R-1）。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 微软官方端点（包内变量，单元测试可替换为本地假服务）。
var (
	outlookTokenURL  = "https://login.microsoftonline.com/consumers/oauth2/v2.0/token"
	outlookGraphBase = "https://graph.microsoft.com"
	outlookIMAPAddr  = "outlook.office365.com:993"
	outlookIMAPScope = "https://outlook.office.com/IMAP.AccessAsUser.All offline_access"
)

type cachedToken struct {
	token string
	exp   time.Time
}

var (
	tokMu       sync.Mutex
	tokCache    = map[string]cachedToken{}
	tokInflight = map[string]*sync.Mutex{}
)

func tokenCacheKey(c Card, scope string) string {
	h := sha256.Sum256([]byte(c.Refresh))
	return c.ClientID + "\x00" + hex.EncodeToString(h[:8]) + "\x00" + scope
}

func clearTokenCache(c Card, scope string) {
	tokMu.Lock()
	delete(tokCache, tokenCacheKey(c, scope))
	tokMu.Unlock()
}

func tokenKeyLock(key string) *sync.Mutex {
	tokMu.Lock()
	m := tokInflight[key]
	if m == nil {
		m = &sync.Mutex{}
		tokInflight[key] = m
	}
	tokMu.Unlock()
	return m
}

// ResetTokenCache 供测试清空内存令牌缓存。
func ResetTokenCache() {
	tokMu.Lock()
	tokCache = map[string]cachedToken{}
	tokInflight = map[string]*sync.Mutex{}
	tokMu.Unlock()
}

// fetchOutlookToken 用 refresh_token 换 access_token，内存缓存到过期前 90 秒。
// 同一个账号 + scope 并发刷新时（如同时收 INBOX 和 Junk）只发一次令牌请求。
func fetchOutlookToken(ctx context.Context, hc *http.Client, c Card, scope string) (string, error) {
	key := tokenCacheKey(c, scope)
	now := time.Now()
	tokMu.Lock()
	if ct, ok := tokCache[key]; ok && ct.exp.After(now.Add(90*time.Second)) {
		tokMu.Unlock()
		return ct.token, nil
	}
	tokMu.Unlock()

	kl := tokenKeyLock(key)
	kl.Lock()
	defer kl.Unlock()

	now = time.Now()
	tokMu.Lock()
	if ct, ok := tokCache[key]; ok && ct.exp.After(now.Add(90*time.Second)) {
		tokMu.Unlock()
		return ct.token, nil
	}
	tokMu.Unlock()

	if c.ClientID == "" || c.Refresh == "" {
		return "", errors.New("取件失败：卡密缺少 client_id 或 refresh_token")
	}
	form := url.Values{
		"client_id":     {c.ClientID},
		"refresh_token": {c.Refresh},
		"grant_type":    {"refresh_token"},
	}
	if scope != "" {
		form.Set("scope", scope)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", outlookTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("微软令牌地址不对")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", errors.New(c.Redact(shortDirectNetErr(err)))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", errors.New(c.Redact(shortDirectNetErr(err)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("微软令牌接口返回异常（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode >= 400 || out.AccessToken == "" {
		msg := out.ErrorDesc
		if msg == "" {
			msg = out.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		if r := []rune(msg); len(r) > 200 {
			msg = string(r[:200]) + "…"
		}
		return "", errors.New("取件失败：" + c.Redact(msg))
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl < 2*time.Minute {
		ttl = 5 * time.Minute
	}
	tokMu.Lock()
	tokCache[key] = cachedToken{token: out.AccessToken, exp: now.Add(ttl)}
	tokMu.Unlock()
	return out.AccessToken, nil
}

// queryOutlookDirect 直接连微软官方接口收信：先试 Graph API，失败自动回退 IMAP XOAUTH2。
func queryOutlookDirect(ctx context.Context, hc *http.Client, c Card, folder string, top int) ([]Mail, error) {
	if folder != "Junk" {
		folder = "INBOX"
	}
	if top <= 0 {
		top = 20
	}
	ms, graphErr := queryOutlookGraph(ctx, hc, c, folder, top)
	if graphErr == nil {
		return ms, nil
	}
	// 上下文已超时或取消：不再浪费时间回退
	if ctx.Err() != nil {
		return nil, graphErr
	}
	// Graph 失败（例如卡密仅含 IMAP 权限或 Graph 临时受限）：回退 IMAP XOAUTH2
	ms, imapErr := queryOutlookIMAP(ctx, hc, c, folder, top)
	if imapErr == nil {
		return ms, nil
	}
	return nil, errors.New(c.Redact(fmt.Sprintf("%s（IMAP 回退也失败：%s）", graphErr.Error(), imapErr.Error())))
}

func queryOutlookGraph(ctx context.Context, hc *http.Client, c Card, folder string, top int) ([]Mail, error) {
	tok, err := fetchOutlookToken(ctx, hc, c, "")
	if err != nil {
		return nil, err
	}
	ms, status, err := doGraphMessages(ctx, hc, c, tok, folder, top)
	if err != nil && status == http.StatusUnauthorized {
		// 缓存的令牌恰好过期或被撤销：清缓存重换一次再试
		clearTokenCache(c, "")
		tok, err = fetchOutlookToken(ctx, hc, c, "")
		if err != nil {
			return nil, err
		}
		ms, _, err = doGraphMessages(ctx, hc, c, tok, folder, top)
	}
	return ms, err
}

func doGraphMessages(ctx context.Context, hc *http.Client, c Card, token, folder string, top int) ([]Mail, int, error) {
	gf := "inbox"
	if folder == "Junk" {
		gf = "junkemail"
	}
	q := url.Values{
		"$top":     {strconv.Itoa(top)},
		"$orderby": {"receivedDateTime desc"},
		"$select":  {"id,subject,from,toRecipients,receivedDateTime,bodyPreview,body"},
	}
	endpoint := strings.TrimRight(outlookGraphBase, "/") + "/v1.0/me/mailFolders/" + gf + "/messages?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, 0, errors.New("微软 Graph 地址不对")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, errors.New(c.Redact(shortDirectNetErr(err)))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, errors.New(c.Redact(shortDirectNetErr(err)))
	}
	if resp.StatusCode >= 400 {
		var ge struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if json.Unmarshal(raw, &ge) == nil && (ge.Error.Message != "" || ge.Error.Code != "") {
			msg = strings.TrimSpace(ge.Error.Code + ": " + ge.Error.Message)
		}
		if r := []rune(msg); len(r) > 200 {
			msg = string(r[:200]) + "…"
		}
		return nil, resp.StatusCode, errors.New("取件失败：" + c.Redact(msg))
	}
	var out struct {
		Value []struct {
			ID               string `json:"id"`
			Subject          string `json:"subject"`
			ReceivedDateTime string `json:"receivedDateTime"`
			BodyPreview      string `json:"bodyPreview"`
			From             *struct {
				EmailAddress struct {
					Name    string `json:"name"`
					Address string `json:"address"`
				} `json:"emailAddress"`
			} `json:"from"`
			ToRecipients []struct {
				EmailAddress struct {
					Name    string `json:"name"`
					Address string `json:"address"`
				} `json:"emailAddress"`
			} `json:"toRecipients"`
			Body struct {
				ContentType string `json:"contentType"`
				Content     string `json:"content"`
			} `json:"body"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("微软 Graph 返回的不是 JSON（HTTP %d）", resp.StatusCode)
	}
	mails := make([]Mail, 0, len(out.Value))
	for _, it := range out.Value {
		from := ""
		if it.From != nil {
			n, addr := strings.TrimSpace(it.From.EmailAddress.Name), strings.TrimSpace(it.From.EmailAddress.Address)
			if n != "" && addr != "" && !strings.EqualFold(n, addr) {
				from = n + " <" + addr + ">"
			} else if addr != "" {
				from = addr
			} else {
				from = n
			}
		}
		var tos []string
		for _, r := range it.ToRecipients {
			if addr := strings.TrimSpace(r.EmailAddress.Address); addr != "" {
				tos = append(tos, addr)
			}
		}
		var bodyText, htmlBody string
		if strings.EqualFold(it.Body.ContentType, "html") {
			htmlBody = it.Body.Content
			bodyText = HTMLToText(htmlBody)
		} else {
			bodyText = strings.TrimSpace(it.Body.Content)
		}
		preview := strings.TrimSpace(it.BodyPreview)
		if preview == "" {
			preview = trimRunes(strings.Join(strings.Fields(bodyText), " "), 180)
		}
		mails = append(mails, Mail{
			ID:         it.ID,
			Subject:    it.Subject,
			From:       from,
			To:         strings.Join(tos, ", "),
			ReceivedAt: it.ReceivedDateTime,
			Preview:    preview,
			Body:       bodyText,
			HTMLBody:   htmlBody,
			Code:       ExtractCode(it.Subject, bodyText, htmlBody),
			Folder:     folder,
		})
	}
	return mails, resp.StatusCode, nil
}

// ---------- IMAP4rev1 + TLS + XOAUTH2 回退通道（纯 Go 标准库，经 hc.Transport.DialContext 拨号） ----------

func dialForIMAP(ctx context.Context, hc *http.Client, addr string) (net.Conn, error) {
	if hc != nil {
		if tr, ok := hc.Transport.(*http.Transport); ok && tr != nil && tr.DialContext != nil {
			return tr.DialContext(ctx, "tcp", addr)
		}
	}
	return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", addr)
}

func queryOutlookIMAP(ctx context.Context, hc *http.Client, c Card, folder string, top int) ([]Mail, error) {
	tok, err := fetchOutlookToken(ctx, hc, c, outlookIMAPScope)
	if err != nil {
		return nil, err
	}
	ms, authErr, err := doIMAPFetch(ctx, hc, c, tok, folder, top)
	if err != nil && authErr {
		clearTokenCache(c, outlookIMAPScope)
		tok, err = fetchOutlookToken(ctx, hc, c, outlookIMAPScope)
		if err != nil {
			return nil, err
		}
		ms, _, err = doIMAPFetch(ctx, hc, c, tok, folder, top)
	}
	return ms, err
}

func doIMAPFetch(ctx context.Context, hc *http.Client, c Card, token, folder string, top int) ([]Mail, bool, error) {
	rawConn, err := dialForIMAP(ctx, hc, outlookIMAPAddr)
	if err != nil {
		return nil, false, errors.New(c.Redact(shortDirectNetErr(err)))
	}
	host, _, _ := net.SplitHostPort(outlookIMAPAddr)
	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	// 测试允许连本地自签 TLS 服务器（非微软域名的测试地址由 test hook 设置）
	if imapTestTLSConfig != nil {
		tlsCfg = imapTestTLSConfig
	}
	conn := tls.Client(rawConn, tlsCfg)
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	}
	defer conn.Close()
	if err := conn.HandshakeContext(ctx); err != nil {
		return nil, false, errors.New(c.Redact(shortDirectNetErr(err)))
	}

	im := &imapConn{c: conn, br: bufio.NewReaderSize(conn, 64*1024)}
	// 读取服务器欢迎语
	if _, err := im.readLine(); err != nil {
		return nil, false, errors.New(c.Redact(shortDirectNetErr(err)))
	}

	// 1. XOAUTH2 登录
	sasl := base64.StdEncoding.EncodeToString([]byte("user=" + c.Email + "\x01auth=Bearer " + token + "\x01\x01"))
	if _, err := im.cmd("AUTHENTICATE XOAUTH2 " + sasl); err != nil {
		return nil, true, errors.New("取件失败：IMAP 登录失败（" + c.Redact(err.Error()) + "）")
	}

	// 2. 只读打开文件夹（EXAMINE 不改服务器已读标记）
	box := "INBOX"
	if folder == "Junk" {
		box = "Junk"
	}
	if _, err := im.cmd(`EXAMINE "` + box + `"`); err != nil {
		return nil, false, errors.New("取件失败：打不开文件夹 " + box + "（" + c.Redact(err.Error()) + "）")
	}

	// 3. 查全部 UID，取最新 top 封
	lines, err := im.cmd("UID SEARCH ALL")
	if err != nil {
		return nil, false, errors.New("取件失败：IMAP 搜索失败（" + c.Redact(err.Error()) + "）")
	}
	var uids []string
	for _, l := range lines {
		if strings.HasPrefix(l, "* SEARCH") {
			fields := strings.Fields(strings.TrimPrefix(l, "* SEARCH"))
			uids = append(uids, fields...)
		}
	}
	if len(uids) == 0 {
		_, _ = im.cmd("LOGOUT")
		return []Mail{}, false, nil
	}
	if len(uids) > top {
		uids = uids[len(uids)-top:]
	}

	// 4. 一次往返批量拉取 RFC822 原文
	fetched, err := im.fetchRFC822(strings.Join(uids, ","))
	_, _ = im.cmd("LOGOUT")
	if err != nil {
		return nil, false, errors.New("取件失败：IMAP 取信失败（" + c.Redact(err.Error()) + "）")
	}
	mails := make([]Mail, 0, len(fetched))
	for _, f := range fetched {
		m := parseRFC822(f.uid, folder, f.raw)
		mails = append(mails, m)
	}
	SortNewest(mails)
	return mails, false, nil
}

// imapTestTLSConfig 仅供单测注入本地 TLS 配置。
var imapTestTLSConfig *tls.Config

type imapConn struct {
	c   net.Conn
	br  *bufio.Reader
	seq int
}

func (im *imapConn) nextTag() string {
	im.seq++
	return fmt.Sprintf("A%d", im.seq)
}

func (im *imapConn) readLine() (string, error) {
	line, err := im.br.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (im *imapConn) cmd(command string) ([]string, error) {
	tag := im.nextTag()
	if _, err := io.WriteString(im.c, tag+" "+command+"\r\n"); err != nil {
		return nil, err
	}
	var untagged []string
	for {
		line, err := im.readLine()
		if err != nil {
			return untagged, err
		}
		if strings.HasPrefix(line, "+") {
			// SASL 错误续行：回空行拿最终 NO/BAD 说明
			_, _ = io.WriteString(im.c, "\r\n")
			continue
		}
		if strings.HasPrefix(line, tag+" ") {
			rest := strings.TrimPrefix(line, tag+" ")
			if strings.HasPrefix(rest, "OK") {
				return untagged, nil
			}
			return untagged, errors.New(rest)
		}
		untagged = append(untagged, line)
	}
}

type imapRawMsg struct {
	uid string
	raw []byte
}

var (
	reIMAPUID     = regexp.MustCompile(`(?i)\bUID\s+([0-9]+)`)
	reIMAPLiteral = regexp.MustCompile(`\{([0-9]+)\}$`)
)

func (im *imapConn) fetchRFC822(uidSet string) ([]imapRawMsg, error) {
	tag := im.nextTag()
	if _, err := io.WriteString(im.c, tag+" UID FETCH "+uidSet+" (UID RFC822)\r\n"); err != nil {
		return nil, err
	}
	var out []imapRawMsg
	for {
		line, err := im.readLine()
		if err != nil {
			return out, err
		}
		if strings.HasPrefix(line, tag+" ") {
			rest := strings.TrimPrefix(line, tag+" ")
			if strings.HasPrefix(rest, "OK") {
				return out, nil
			}
			return out, errors.New(rest)
		}
		if !strings.HasPrefix(line, "* ") {
			continue
		}
		uid := ""
		if m := reIMAPUID.FindStringSubmatch(line); len(m) >= 2 {
			uid = m[1]
		}
		lm := reIMAPLiteral.FindStringSubmatch(line)
		if len(lm) < 2 {
			continue
		}
		size, err := strconv.Atoi(lm[1])
		if err != nil || size < 0 || size > 16<<20 {
			return out, errors.New("邮件体积异常")
		}
		raw := make([]byte, size)
		if _, err := io.ReadFull(im.br, raw); err != nil {
			return out, err
		}
		// 读完这封 FETCH 的收尾行（Outlook IMAP 有时把 UID 放在 literal 后面）
		tail, err := im.readLine()
		if err != nil {
			return out, err
		}
		if uid == "" {
			if m := reIMAPUID.FindStringSubmatch(tail); len(m) >= 2 {
				uid = m[1]
			}
		}
		out = append(out, imapRawMsg{uid: uid, raw: raw})
	}
}

func decodeMIMEHeader(s string) string {
	if s == "" {
		return ""
	}
	dec := mime.WordDecoder{
		CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
			return input, nil
		},
	}
	out, err := dec.DecodeHeader(s)
	if err != nil {
		return s
	}
	return out
}

func parseRFC822(uid, folder string, raw []byte) Mail {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		body := strings.TrimSpace(string(raw))
		return Mail{ID: "imap:" + uid, Folder: folder, Body: body, Preview: trimRunes(body, 180)}
	}
	subj := decodeMIMEHeader(msg.Header.Get("Subject"))
	from := decodeMIMEHeader(msg.Header.Get("From"))
	to := decodeMIMEHeader(msg.Header.Get("To"))
	receivedAt := strings.TrimSpace(msg.Header.Get("Date"))
	if t, err := msg.Header.Date(); err == nil {
		receivedAt = t.UTC().Format(time.RFC3339)
	}
	var bodyText, htmlBody string
	extractParts(msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"), msg.Body, &bodyText, &htmlBody)
	if bodyText == "" && htmlBody != "" {
		bodyText = HTMLToText(htmlBody)
	}
	preview := trimRunes(strings.Join(strings.Fields(bodyText), " "), 180)
	id := ""
	if uid != "" {
		id = "imap:" + uid
	}
	return Mail{
		ID:         id,
		Subject:    subj,
		From:       from,
		To:         to,
		ReceivedAt: receivedAt,
		Preview:    preview,
		Body:       strings.TrimSpace(bodyText),
		HTMLBody:   htmlBody,
		Code:       ExtractCode(subj, bodyText, htmlBody),
		Folder:     folder,
	}
}

func extractParts(ctHeader, cteHeader string, r io.Reader, bodyText, htmlBody *string) {
	if ctHeader == "" {
		ctHeader = "text/plain"
	}
	mt, params, err := mime.ParseMediaType(ctHeader)
	if err != nil {
		mt = "text/plain"
	}
	mt = strings.ToLower(mt)
	if strings.HasPrefix(mt, "multipart/") && params["boundary"] != "" {
		mr := multipart.NewReader(r, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			disp := strings.ToLower(part.Header.Get("Content-Disposition"))
			if strings.Contains(disp, "attachment") {
				continue
			}
			extractParts(part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding"), part, bodyText, htmlBody)
			if *bodyText != "" && *htmlBody != "" {
				break
			}
		}
		return
	}
	if mt != "text/plain" && mt != "text/html" {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r, 4<<20))
	if err != nil {
		return
	}
	decoded := decodeTransfer(raw, cteHeader)
	if mt == "text/html" && *htmlBody == "" {
		*htmlBody = string(decoded)
	} else if mt == "text/plain" && *bodyText == "" {
		*bodyText = string(decoded)
	}
}

func decodeTransfer(raw []byte, cte string) []byte {
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "base64":
		cleaned := bytes.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, raw)
		if b, err := base64.StdEncoding.DecodeString(string(cleaned)); err == nil {
			return b
		}
	case "quoted-printable":
		if b, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw))); err == nil {
			return b
		}
	}
	return raw
}

func trimRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func shortDirectNetErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	s := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(s, "Client.Timeout") || strings.Contains(s, "timeout"):
		return "连接微软收信接口超时"
	case strings.Contains(s, "REJECT") || strings.Contains(s, "socks"):
		return "这个实例的线路不通：" + s
	case errors.Is(err, io.EOF) || strings.HasSuffix(s, "EOF"):
		return "微软收信连接中断（稍后会自动重试）"
	}
	return "连不上微软收信接口：" + s
}
