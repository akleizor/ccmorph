package modelsdev

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestGetDelegatesURLHeadersTimeoutAndOutcome(t *testing.T) {
	type ctxKey struct{}
	wantCtx := context.WithValue(context.Background(), ctxKey{}, "modelsdev-test")
	wantTimeout := 7 * time.Second
	wantHeaders := [][2]string{{"User-Agent", UserAgent}}

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		var (
			gotCtx     context.Context
			gotURL     string
			gotHeader  [][2]string
			gotTimeout time.Duration
		)
		wantBody := []byte(`{"anthropic":{"models":{}}}`)
		got, err := Get(wantCtx, wantTimeout, func(ctx context.Context, url string, header [][2]string, timeout time.Duration) ([]byte, error) {
			gotCtx = ctx
			gotURL = url
			gotHeader = header
			gotTimeout = timeout
			return wantBody, nil
		})
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}
		if gotCtx != wantCtx {
			t.Errorf("ctx mismatch: got %v, want %v", gotCtx, wantCtx)
		}
		if gotURL != URL {
			t.Errorf("url = %q, want %q", gotURL, URL)
		}
		if !reflect.DeepEqual(gotHeader, wantHeaders) {
			t.Errorf("header = %v, want %v", gotHeader, wantHeaders)
		}
		if gotTimeout != wantTimeout {
			t.Errorf("timeout = %v, want %v", gotTimeout, wantTimeout)
		}
		if string(got) != string(wantBody) {
			t.Errorf("body = %q, want %q", got, wantBody)
		}
	})

	t.Run("offline", func(t *testing.T) {
		t.Setenv("CCMORPH_MODELSDEV_OFFLINE", "1")
		got, err := Get(wantCtx, wantTimeout, func(context.Context, string, [][2]string, time.Duration) ([]byte, error) {
			t.Fatal("offline catalogue reached the transport")
			return nil, nil
		})
		if got != nil || err == nil {
			t.Fatalf("Get offline = (%q, %v), want an error without a body", got, err)
		}
	})

	t.Run("transport error", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("boom")
		got, err := Get(wantCtx, wantTimeout, func(context.Context, string, [][2]string, time.Duration) ([]byte, error) {
			return nil, wantErr
		})
		if !errors.Is(err, wantErr) || got != nil {
			t.Fatalf("Get = (%q, %v), want (nil, %v)", got, err, wantErr)
		}
	})
}
