package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/wire"
)

// TokenShaped reports whether s has the shape every Claude OAuth token has:
// "sk-ant-oat01-" followed by a long run of URL-safe characters. It is the
// paste-time judgment — the one that needs no network; only Anthropic can
// judge a well-shaped token.
func TokenShaped(s string) bool {
	const prefix = "sk-ant-oat01-"
	if !strings.HasPrefix(s, prefix) || len(s) < len(prefix)+20 {
		return false
	}
	for _, c := range s[len(prefix):] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// StoredSignin reads the Claude-account sign-in without changing it.
func StoredSignin(home string) (access, refresh string, known bool) {
	return StoredSigninWith(home, util.ReadSigninKeychain)
}

// StoredSigninWith reads the sign-in using the supplied macOS keychain reader.
func StoredSigninWith(home string, readKeychain func(string, string) ([]byte, error)) (access, refresh string, known bool) {
	oauth, err := util.ReadClaudeOAuth(home, readKeychain, true)
	if err != nil {
		return "", "", false
	}
	return oauth.AccessToken, oauth.RefreshToken, true
}

// ProbeToken is the never-failing check of a Claude OAuth token: the HTTP
// status of a Bearer-only listing request to Anthropic, "000" when nothing
// answered. The token travels in-process, never on a command line; an
// x-api-key header is never sent, because the launch that spends this token
// sends none.
func ProbeToken(token string) (code string) {
	res := NativeReq{
		URL:     ctxwindow.APIURL(wire.AnthropicBaseURL, "/v1/models?limit=1000"),
		Headers: [][2]string{{"Authorization", "Bearer " + token}, {"anthropic-version", wire.AnthropicVersion}},
		Connect: 2 * time.Second,
		Window:  5 * time.Second,
	}.Do(context.Background())
	if res.Answered && res.Status > 0 {
		return fmt.Sprintf("%03d", res.Status)
	}
	return "000"
}
