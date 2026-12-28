package cli

import "testing"

func TestInstallMainDoesNotExposePublicInstallVerb(t *testing.T) {
	if ownVerbs["install"] {
		t.Error("ownVerbs exposes install; it is internal to ccmorph-core only")
	}
	if _, ok := verbArity["install"]; ok {
		t.Error("verbArity exposes install; it is internal to ccmorph-core only")
	}
	for _, verb := range unboundedVerbs {
		if verb == "install" {
			t.Error("unboundedVerbs exposes install; it is internal to ccmorph-core only")
		}
	}
	for _, verb := range realVerbs {
		if verb == "install" {
			t.Error("realVerbs exposes install; it is internal to ccmorph-core only")
		}
	}
}
