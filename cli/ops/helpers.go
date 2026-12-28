package ops

import (
	"context"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
)

func jsonOut(v any) string { return string(ordjson.Marshal(v, false)) }

func asObj(v any) *ordjson.Obj { o, _ := v.(*ordjson.Obj); return o }

func getKey(o *ordjson.Obj, k string) any {
	if o == nil {
		return nil
	}
	v, _ := o.Get(k)
	return v
}

func loadJSON(path string) (any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ordjson.Parse(b)
}

func readConf(path string) (map[string]string, error) {
	_, fields, err := ctxwindow.ReadConf(path)
	return fields, err
}

func envGetenv(strip []string) func(string) string {
	if len(strip) == 0 {
		return os.Getenv
	}
	return func(k string) string {
		if slices.Contains(strip, k) {
			return ""
		}
		return os.Getenv(k)
	}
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
