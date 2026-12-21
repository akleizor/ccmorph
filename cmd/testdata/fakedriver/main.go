// Command fakedriver implements the bridge contract for the CLI process test.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	key := os.Getenv("DEMO_KEY")
	if key == "" || strings.Contains(strings.Join(os.Args, " "), key) || os.Getenv("DEMO_SETTING") != "yes" ||
		os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("CLAUDECODE") != "" || os.Getenv("CCMORPH_OTHER") != "" {
		log.Fatal("unexpected environment")
	}
	auth := filepath.Join(os.Getenv("HOME"), "auth")
	if len(os.Args) != 6 || !strings.HasPrefix(os.Args[2], "--tmp=/") || os.Args[3] != "demo" || os.Args[4] != filepath.Join(auth, "demo") || os.Args[5] != filepath.Join(auth, ".demo.bridge") {
		log.Fatal("unexpected start arguments")
	}
	port := os.Args[1]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"version":"1"}`) })
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"example"}]}`) })
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"type":"message"}`) })
	log.Fatal(http.ListenAndServe("127.0.0.1:"+port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ready" && r.Header.Get("X-Api-Key") != key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})))
}
