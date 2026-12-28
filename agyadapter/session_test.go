package agyadapter

import (
	"slices"
	"testing"
	"time"
)

func TestEffortCandidatesLadderAndAdvertisedFilter(t *testing.T) {
	t.Parallel()
	if got := effortCandidates("high", []string{"low", "medium"}); !slices.Equal(got, []string{"medium"}) {
		t.Fatalf("clamp down = %v, want [medium]", got)
	}
	if got := effortCandidates("none", []string{"low", "high"}); !slices.Equal(got, []string{"low"}) {
		t.Fatalf("none -> lowest advertised = %v, want [low]", got)
	}
	if got := effortCandidates("none", []string{"custom"}); len(got) != 0 {
		t.Fatalf("none with unmatched advertised = %v, want nil", got)
	}
}

func TestSessionPoolPrefixMatchAndLRUEviction(t *testing.T) {
	t.Parallel()
	c := &acpClient{}
	r := &acpRunner{client: c}
	fp := sessionFingerprint("m", "", "sys", [32]byte{})
	h1 := [32]byte{1}
	h2 := [32]byte{2}
	h3 := [32]byte{3}

	// Put maxCachedSessions+2 entries; oldest two must be evicted.
	base := time.Now().Add(-time.Hour)
	for i := 0; i < maxCachedSessions+2; i++ {
		id := string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
		s := &cachedSession{sessionID: id, fp: fp, toolTag: "tag-" + id, msgHashes: [][32]byte{h1}}
		r.putSession(c, s)
		r.mu.Lock()
		r.sessions[id].lastUsed = base.Add(time.Duration(i) * time.Second)
		r.mu.Unlock()
	}
	r.mu.Lock()
	gotLen := len(r.sessions)
	r.mu.Unlock()
	if gotLen != maxCachedSessions {
		t.Fatalf("cached sessions = %d, want %d", gotLen, maxCachedSessions)
	}

	// Longer matching prefix wins over shorter prefix.
	r.putSession(c, &cachedSession{sessionID: "deep", fp: fp, toolTag: "tag-deep", msgHashes: [][32]byte{h1, h2}})
	if tag := r.preferredToolTag(fp, [][32]byte{h1, h2, h3}); tag != "tag-deep" {
		t.Fatalf("preferredToolTag = %q, want tag-deep", tag)
	}
	claimed := r.claimSession(fp, [][32]byte{h1, h2, h3})
	if claimed == nil || claimed.sessionID != "deep" {
		t.Fatalf("claimSession = %+v, want deep", claimed)
	}
}
