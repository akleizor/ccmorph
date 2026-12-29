package ops

import (
	"context"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
)

func readConf(path string) (map[string]string, error) {
	_, fields, err := ctxwindow.ReadConf(path)
	return fields, err
}

func keyedHeaders(key string) [][2]string {
	return [][2]string{{"x-api-key", key}, {"Authorization", "Bearer " + key}}
}

func listingHeaders(key string, extra ...string) [][2]string {
	out := keyedHeaders(key)
	for _, h := range extra {
		if k, v, ok := strings.Cut(h, ":"); ok {
			out = append(out, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
		}
	}
	return out
}

func listingBody(base, key string, strip []string, connect, window time.Duration, extra ...string) (string, bool) {
	res := store.NativeReq{
		URL:     listingURL(base),
		Headers: listingHeaders(key, extra...),
		Strip:   strip,
		Connect: connect,
		Window:  window,
	}.Do(context.Background())
	if res.Err != nil || !res.Answered || res.Status < 200 || res.Status >= 300 {
		return "", false
	}
	return string(res.Body), true
}
