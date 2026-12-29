package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf16"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quirks"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/translator"
)

// q is a string encoded as Python's json.dumps ASCII-only scalar. Route
// identity hashing depends on byte-for-byte parity with the shim.
func q(v string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range v {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r >= ' ' && r <= '~':
			b.WriteRune(r)
		case r > 0xFFFF:
			a, c := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, a, c)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func shimEnvLookup(shimEnv []string) func(string) string {
	return func(k string) string {
		for i := len(shimEnv) - 1; i >= 0; i-- {
			if v, ok := strings.CutPrefix(shimEnv[i], k+"="); ok {
				return v
			}
		}
		return ""
	}
}

// shimUserAgent is the passthrough User-Agent the shim states for this profile,
// or "". The shim runs in this process: ask its hooks, built from the profile's
// CCMORPH_* env. A broken env reads as none here; the shim dies loudly at start.
func shimUserAgent(shimEnv []string) string {
	h, err := quirks.FromGetenv(shimEnvLookup(shimEnv))
	if err != nil || h.TranslatorUserAgent == nil {
		return ""
	}
	return strings.TrimSpace(h.TranslatorUserAgent())
}

func renderConfig(rows []Row, key string, port int, upstream, proxy string, shimEnv []string) translator.Config {
	models := make([]translator.ModelRoute, 0, len(rows))
	hasPassthrough := false
	for _, r := range rows {
		if !safeModelID.MatchString(r.Model) {
			logf("omitting model id with unsafe characters: %s", shim.PyRepr(ordjson.TruncRunes(r.Model, 60)))
			continue
		}
		switch r.Dialect {
		case "anthropic", "responses", "chat", "chat-noreason", "gemini":
		default:
			continue
		}
		route := translator.ModelRoute{
			Name:    r.Model,
			Dialect: r.Dialect,
		}
		if r.capped() {
			route.MaxTokens = *r.Cap
		}
		// The thinking override is an Anthropic-dialect field: a row of any other
		// dialect carrying nothink must not set it.
		if r.Dialect == "anthropic" {
			hasPassthrough = true
			route.Nothink = r.Nothink
		}
		models = append(models, route)
	}

	ua := ""
	if hasPassthrough {
		ua = shimUserAgent(shimEnv)
	}

	// env.CCMORPH_UPSTREAM_PROXY sends the translator's upstream calls through an
	// HTTP CONNECT proxy. netroute.Parse decides whether the knob is usable and
	// returns the canonical spelling; an unusable knob renders no proxy_url so
	// the translator keeps the environment's resolution. An inherited NO_PROXY
	// exemption does not bypass this explicit profile route, while a loopback
	// upstream is still dialed directly.
	proxyURL := ""
	if u := netroute.Parse(proxy); u != nil {
		if up, err := url.Parse(upstream); err != nil || !netroute.Loopback(up) {
			proxyURL = u.String()
		}
	}

	return translator.Config{
		Host:           "127.0.0.1",
		Port:           port,
		APIKey:         key,
		Upstream:       upstream,
		OpenAIBase:     ctxwindow.APIURL(upstream, "/v1"),
		ProxyURL:       proxyURL,
		UserAgent:      ua,
		AffinityHeader: quirks.AffinityHeader(shimEnvLookup(shimEnv)),
		RequestRetry:   3,
		Models:         models,
	}
}

func redactConfig(cfg translator.Config) translator.Config {
	if cfg.ProxyURL != "" {
		cfg.ProxyURL = profile.RedactURL(cfg.ProxyURL)
	}
	if cfg.APIKey != "" {
		cfg.APIKey = "<redacted>"
	}
	return cfg
}

func marshalConfig(cfg translator.Config) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		panic(fmt.Errorf("cannot encode translator config: %w", err))
	}
	return buf.String()
}

func render(rows []Row, key string, port int, upstream, proxy string, shimEnv []string) string {
	return marshalConfig(renderConfig(rows, key, port, upstream, proxy, shimEnv))
}
