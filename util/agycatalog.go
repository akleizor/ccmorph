package util

import (
	"encoding/json"
	"sync"
)

// The Antigravity catalogue and its auth-kind check are read by two owners:
// the bridge (bridge.go, which hands the catalogue to a bridge whose sign-ins
// are all Antigravity) and the quota reader, which names the ids a plan pool
// covers. Both ask here, so one list and one predicate answer for both —
// neither reader carries its own copy of either (#1250).

// antigravityCatalogOnce guards the parsed form of the embedded catalogue:
// read-only after the first read, so concurrent profile reads share it.
var (
	antigravityCatalogOnce  sync.Once
	antigravityCatalogNames map[string]string
)

// AntigravityCatalogName is one model id's display name in the embedded
// Antigravity catalogue: the name a plan pool's description spells the model
// by, for a served id the provider's own list answered without one. false
// when the catalogue does not name the id.
func AntigravityCatalogName(id string) (string, bool) {
	antigravityCatalogOnce.Do(func() {
		var doc struct {
			Antigravity []struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
			} `json:"antigravity"`
		}
		if json.Unmarshal(antigravityCatalogJSON, &doc) == nil {
			antigravityCatalogNames = make(map[string]string, len(doc.Antigravity))
			for _, m := range doc.Antigravity {
				if m.ID != "" && m.DisplayName != "" {
					antigravityCatalogNames[m.ID] = m.DisplayName
				}
			}
		}
	})
	name, ok := antigravityCatalogNames[id]
	return name, ok
}

// AntigravityAuthDir is whether every sign-in in the dir is an Antigravity
// one — the bridge's own gate for taking the embedded catalogue (#1250),
// shared with the quota reader so the two cannot disagree about which auth
// directory the catalogue describes.
func AntigravityAuthDir(dir string) bool { return antigravityOnly(dir) }
