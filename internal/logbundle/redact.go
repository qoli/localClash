package logbundle

import (
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"strings"
)

var proxyURI = regexp.MustCompile(`(?i)\b(?:ssr?|vmess|vless|trojan|hysteria2?|hy2|tuic)://[^\s"'<>]+`)
var httpURL = regexp.MustCompile(`https?://[^\s"'<>\\]+`)
var bearer = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*[:=]\s*)(?:basic|bearer)\s+[^\s"',;]+`)
var credential = regexp.MustCompile(`(?i)\b(password|passwd|secret|access_token|refresh_token|api[_-]?key|authorization|token)(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}]+)`)

type redactor struct{ secret string }

func decodeJSON(s string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(s))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, io.ErrUnexpectedEOF
	}
	return value, nil
}

func (r redactor) text(s string) string {
	if r.secret != "" {
		s = strings.ReplaceAll(s, r.secret, "<redacted>")
	}
	s = proxyURI.ReplaceAllString(s, "<proxy-uri>")
	s = httpURL.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return "<redacted-url>"
		}
		u.User = nil
		if u.Path != "" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
			u.Path, u.RawPath = "/<path>", ""
		}
		if u.RawQuery != "" || u.Fragment != "" {
			u.RawQuery, u.Fragment = "<redacted>", ""
		}
		return u.String()
	})
	s = bearer.ReplaceAllString(s, "${1}<redacted>")
	return credential.ReplaceAllString(s, "${1}${2}<redacted>")
}

func (r redactor) value(v any) any {
	switch x := v.(type) {
	case string:
		if nested, err := decodeJSON(x); err == nil && nested != nil {
			if _, scalar := nested.(string); !scalar {
				b, _ := json.Marshal(r.value(nested))
				return string(b)
			}
		}
		return r.text(x)
	case []any:
		for i := range x {
			x[i] = r.value(x[i])
		}
	case map[string]any:
		for key, item := range x {
			switch strings.ToLower(key) {
			case "password", "passwd", "secret", "authorization", "access_token", "refresh_token", "api_key", "api-key", "apikey", "token", "uris", "subscription_urls":
				x[key] = "<redacted>"
			default:
				x[key] = r.value(item)
			}
		}
	}
	return v
}

func (r redactor) line(s string) string {
	if value, err := decodeJSON(s); err == nil {
		data, _ := json.Marshal(r.value(value))
		return string(data)
	}
	return r.text(s)
}
