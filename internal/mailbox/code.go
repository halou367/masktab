package mailbox

import (
	"html"
	"regexp"
	"strconv"
	"strings"
)

var (
	reHTMLSkips = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`),
		regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`),
		regexp.MustCompile(`(?is)<head[^>]*>.*?</head>`),
		regexp.MustCompile(`(?is)<title[^>]*>.*?</title>`),
	}
	reHTMLBlock = regexp.MustCompile(`(?i)</?(br|p|div|li|tr|td|th|h[1-6]|section|article|header|footer|table)[^>]*>`)
	reHTMLTag   = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaceRun  = regexp.MustCompile(`[ \t\r\f\v]+`)
	reBlankRun  = regexp.MustCompile(`\n\s*\n+`)

	reVerifyHint = regexp.MustCompile(`(?i)(verify|verification|confirm|confirmation|code|otp|passcode|login|sign[\s-]?in|log[\s-]?in|auth|security|one[\s-]?time|验证|校验|动态码|安全码|安全代码|认证码|登录码|确认码|認証|確認|コード|検証|인증)`)
	reCodeKW     = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:verification\s*code|security\s*code|login\s*code|sign[- ]?in\s*code|one[- ]?time\s*(?:code|password|passcode)|passcode|otp|auth(?:entication)?\s*code|confirm(?:ation)?\s*code|验证码|校验码|动态码|安全代码|安全码|认证码|登录码|一時的な認証コード|一時検証コード|認証コード|確認コード|인증\s*코드)[^\p{L}0-9]{0,28}([0-9]{4,8}|[0-9]{3}[- ][0-9]{3})(?:\b|[^0-9])`),
		regexp.MustCompile(`(?i)(?:code|pin|码|コード)\s*(?:is|为|是|:|：)\s*([0-9]{4,8}|[0-9]{3}[- ][0-9]{3})(?:\b|[^0-9])`),
		regexp.MustCompile(`(?i)\b([0-9]{4,8}|[0-9]{3}[- ][0-9]{3})\s*(?:is your|为您的|是您的)\s*(?:verification|security|login|one[- ]?time|confirmation|auth|验证|登录|安全)`),
	}
	reStandaloneCode = regexp.MustCompile(`^([0-9]{6}|[0-9]{3}[- ][0-9]{3}|[0-9]{4}|[0-9]{8})$`)
	reSubjectDigits  = regexp.MustCompile(`(?:^|[^0-9#])([0-9]{4,8}|[0-9]{3}-[0-9]{3})(?:[^0-9]|$)`)
)

// HTMLToText 把 HTML 正文转成保留换行结构的可读纯文本（去掉脚本和样式、解开 HTML 实体）。
func HTMLToText(raw string) string {
	if raw == "" {
		return ""
	}
	s := raw
	for _, re := range reHTMLSkips {
		s = re.ReplaceAllString(s, " ")
	}
	s = reHTMLBlock.ReplaceAllString(s, "\n")
	s = reHTMLTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = reSpaceRun.ReplaceAllString(s, " ")
	s = reBlankRun.ReplaceAllString(s, "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

func normDigits(s string) string {
	return strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(s))
}

func isLikelyYear(code string) bool {
	if len(code) != 4 {
		return false
	}
	n, err := strconv.Atoi(code)
	return err == nil && n >= 1990 && n <= 2039
}

// ExtractCode 从邮件主题与正文中识别数字验证码（兼容中 / 英 / 日 / 韩常见验证码模板）。
func ExtractCode(subject, text, htmlBody string) string {
	plain := strings.TrimSpace(text)
	if plain == "" && htmlBody != "" {
		plain = HTMLToText(htmlBody)
	}
	// 同时把 HTML 转纯文本拼一份，避免 text/plain 为空或只带摘要时漏掉验证码
	htmlPlain := ""
	if htmlBody != "" {
		htmlPlain = HTMLToText(htmlBody)
	}
	combined := subject + "\n" + plain
	if htmlPlain != "" && htmlPlain != plain {
		combined += "\n" + htmlPlain
	}

	// 1. 关键词紧邻匹配（最准）
	for _, re := range reCodeKW {
		if m := re.FindStringSubmatch(combined); len(m) >= 2 {
			cand := normDigits(m[1])
			if !isLikelyYear(cand) {
				return cand
			}
		}
	}

	// 2. 主题里含验证关键词时直接抓主题里的 4~8 位数字（如 "[DeepSeek] 418951 验证码"）
	if subject != "" && reVerifyHint.MatchString(subject) {
		if m := reSubjectDigits.FindStringSubmatch(subject); len(m) >= 2 {
			cand := normDigits(m[1])
			if !isLikelyYear(cand) {
				return cand
			}
		}
	}

	// 3. 邮件含验证关键词时，抓独占一行的验证码（如 OpenAI / Apple / GitHub 的大号数字框）
	if reVerifyHint.MatchString(combined) {
		for _, src := range []string{plain, htmlPlain} {
			for _, line := range strings.Split(src, "\n") {
				s := strings.TrimSpace(line)
				if m := reStandaloneCode.FindStringSubmatch(s); len(m) >= 2 {
					cand := normDigits(m[1])
					if !isLikelyYear(cand) {
						return cand
					}
				}
			}
		}
	}
	return ""
}
