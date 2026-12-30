package cli

import "testing"

func TestInstallMainDoesNotExposePublicInstallVerb(t *testing.T) {
	if ownVerbs()["install"] {
		t.Error("ownVerbs() exposes install; it is internal to ccmorph-core only")
	}
	if _, ok := commandArity["install"]; ok {
		t.Error("commandArity exposes install; it is internal to ccmorph-core only")
	}
	for _, verb := range realVerbs() {
		if verb == "install" {
			t.Error("realVerbs() exposes install; it is internal to ccmorph-core only")
		}
	}
}
