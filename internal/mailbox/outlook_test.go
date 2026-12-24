package mailbox

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractCode(t *testing.T) {
	cases := []struct {
		name, subj, text, html, want string
	}{
		{"英文验证码", "Verify your email", "Your verification code is 482913. Valid for 10 minutes.", "", "482913"},
		{"中文验证码", "登录校验", "您的验证码：903412，5分钟内有效。", "", "903412"},
		{"日文独立行OpenAI", "OpenAI の一時的な認証コード", "", "<div><p>この一時検証コードを入力して続行してください:</p><div>418951</div></div>", "418951"},
		{"带连字符", "Security code", "One-time passcode: 123-456", "", "123456"},
		{"主题含验证码", "[DeepSeek] 776512 是你的验证码", "请及时使用", "", "776512"},
		{"普通广告不误报年份", "Shop gifts 2026", "Copyright 2026 Apple Inc. All rights reserved.", "", ""},
		{"确认链接无数字码", "Confirm Your Signup", "Click https://everify.arena.ai/verify?token=abc to confirm.", "", ""},
	}
	for _, tc := range cases {
		if got := ExtractCode(tc.subj, tc.text, tc.html); got != tc.want {
			t.Errorf("%s: ExtractCode = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestOutlookDirectGraphAndTokenCache(t *testing.T) {
	ResetTokenCache()
	defer ResetTokenCache()

	var tokHits, graphHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokHits.Add(1)
			_ = r.ParseForm()
			if r.Form.Get("scope") != "" {
				t.Errorf("Graph 刷新令牌不应强制传 scope，got %q", r.Form.Get("scope"))
			}
			if r.Form.Get("client_id") != fakeCID || r.Form.Get("refresh_token") != fakeRT {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"bad token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"graph-tok-1","expires_in":3600}`))
		case "/v1.0/me/mailFolders/inbox/messages":
			graphHits.Add(1)
			if r.Header.Get("Authorization") != "Bearer graph-tok-1" {
				w.WriteHeader(401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":               "g-1",
						"subject":          "OpenAI の一時的な認証コード",
						"receivedDateTime": "2026-12-23T09:34:32Z",
						"bodyPreview":      "418951",
						"from":             map[string]any{"emailAddress": map[string]any{"name": "OpenAI", "address": "noreply@tm.openai.com"}},
						"toRecipients":     []map[string]any{{"emailAddress": map[string]any{"address": "a@hotmail.com"}}},
						"body":             map[string]any{"contentType": "html", "content": "<p>この一時検証コードを入力して続行してください:</p><p>418951</p>"},
					},
				},
			})
		case "/v1.0/me/mailFolders/junkemail/messages":
			graphHits.Add(1)
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	oldTok, oldGraph := outlookTokenURL, outlookGraphBase
	outlookTokenURL, outlookGraphBase = srv.URL+"/token", srv.URL
	defer func() { outlookTokenURL, outlookGraphBase = oldTok, oldGraph }()

	c := Card{Kind: "outlook", Email: "a@hotmail.com", Password: "p", ClientID: fakeCID, Refresh: fakeRT}
	// 传空 base 或旧默认 https://email.nloop.cc/ 均走内置直连
	ms, err := Query(context.Background(), srv.Client(), "", c, "INBOX", 20)
	if err != nil || len(ms) != 1 || ms[0].ID != "g-1" || ms[0].Code != "418951" || ms[0].Folder != "INBOX" || !strings.Contains(ms[0].From, "OpenAI") {
		t.Fatalf("Graph INBOX 失败：ms=%+v err=%v", ms, err)
	}
	ms2, err := Query(context.Background(), srv.Client(), LegacyRelayBase, c, "Junk", 20)
	if err != nil || len(ms2) != 0 {
		t.Fatalf("Graph Junk 失败：ms=%+v err=%v", ms2, err)
	}
	if tokHits.Load() != 1 || graphHits.Load() != 2 {
		t.Fatalf("令牌缓存未生效：tokHits=%d graphHits=%d", tokHits.Load(), graphHits.Load())
	}
}

func selfSignedTLS(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestOutlookDirectIMAPFallbackAndDialContext(t *testing.T) {
	ResetTokenCache()
	defer ResetTokenCache()

	// 1. 假微软 OAuth2 + 故意返回 403 的假 Graph（迫使触发 IMAP XOAUTH2 回退）
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			if strings.Contains(r.Form.Get("scope"), "IMAP.AccessAsUser.All") {
				_, _ = w.Write([]byte(`{"access_token":"imap-tok-1","expires_in":3600}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"graph-no-perm","expires_in":3600}`))
		default:
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorAccessDenied","message":"no graph permission"}}`))
		}
	}))
	defer httpSrv.Close()

	// 2. 假 TLS IMAP4rev1 服务器
	cert := selfSignedTLS(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	wantSASL := base64.StdEncoding.EncodeToString([]byte("user=imap@hotmail.com\x01auth=Bearer imap-tok-1\x01\x01"))
	rawMail := strings.Join([]string{
		"From: DeepSeek <no-reply@deepseek.com>",
		"To: imap@hotmail.com",
		"Subject: =?UTF-8?B?55m75b2V6aqM6K+B56CB?=", // "登录验证码"
		"Date: Wed, 23 Dec 2026 09:34:29 +0000",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		"你的验证码是 654321，请及时使用。",
	}, "\r\n")

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "* OK IMAP ready\r\n")
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			parts := strings.SplitN(line, " ", 2)
			if len(parts) < 2 {
				continue
			}
			tag, cmd := parts[0], parts[1]
			switch {
			case strings.HasPrefix(cmd, "AUTHENTICATE XOAUTH2 "):
				if strings.TrimPrefix(cmd, "AUTHENTICATE XOAUTH2 ") == wantSASL {
					_, _ = io.WriteString(conn, tag+" OK AUTHENTICATE completed\r\n")
				} else {
					_, _ = io.WriteString(conn, tag+" NO auth failed\r\n")
				}
			case strings.HasPrefix(cmd, "EXAMINE "):
				_, _ = io.WriteString(conn, "* 1 EXISTS\r\n"+tag+" OK EXAMINE completed\r\n")
			case cmd == "UID SEARCH ALL":
				_, _ = io.WriteString(conn, "* SEARCH 101\r\n"+tag+" OK SEARCH completed\r\n")
			case strings.HasPrefix(cmd, "UID FETCH 101 "):
				_, _ = io.WriteString(conn, fmt.Sprintf("* 1 FETCH (UID 101 RFC822 {%d}\r\n%s)\r\n%s OK FETCH completed\r\n", len(rawMail), rawMail, tag))
			case cmd == "LOGOUT":
				_, _ = io.WriteString(conn, "* BYE\r\n"+tag+" OK LOGOUT completed\r\n")
				return
			default:
				_, _ = io.WriteString(conn, tag+" BAD unknown\r\n")
			}
		}
	}()

	oldTok, oldGraph, oldIMAP, oldTLS := outlookTokenURL, outlookGraphBase, outlookIMAPAddr, imapTestTLSConfig
	outlookTokenURL, outlookGraphBase, outlookIMAPAddr = httpSrv.URL+"/token", httpSrv.URL, ln.Addr().String()
	imapTestTLSConfig = &tls.Config{InsecureSkipVerify: true}
	defer func() {
		outlookTokenURL, outlookGraphBase, outlookIMAPAddr, imapTestTLSConfig = oldTok, oldGraph, oldIMAP, oldTLS
	}()

	// 验证 IMAP 回退确实复用了 hc.Transport.DialContext（保证走实例代理线路）
	var imapDialed atomic.Bool
	baseDial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	hc := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr == ln.Addr().String() {
					imapDialed.Store(true)
				}
				return baseDial(ctx, network, addr)
			},
		},
	}

	c := Card{Kind: "outlook", Email: "imap@hotmail.com", Password: "p", ClientID: fakeCID, Refresh: fakeRT}
	ms, err := Query(context.Background(), hc, "", c, "INBOX", 20)
	if err != nil {
		t.Fatalf("IMAP 回退失败：%v", err)
	}
	if !imapDialed.Load() {
		t.Fatal("IMAP 回退没有经 hc.Transport.DialContext 拨号（会绕过实例代理）")
	}
	if len(ms) != 1 || ms[0].ID != "imap:101" || ms[0].Subject != "登录验证码" || ms[0].Code != "654321" {
		t.Fatalf("IMAP 解析结果不对：%+v", ms)
	}
}
