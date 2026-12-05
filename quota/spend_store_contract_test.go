package quota

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// kind42Receipt is one complete gw receipt: the same stamp, price and token
// buckets in every case, with only the response_id spelling varying. field is
// the raw member including its trailing comma, or "" for a receipt with no
// response_id member at all.
func kind42Receipt(field, stamp string) []byte {
	return []byte(fmt.Sprintf(`{%s"schema":1,"profile":"gw","timestamp":%q,`+
		`"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5},"complete":true}`,
		field, stamp))
}

// kind42WantSpend is the one contract every kind 42 fixture checks: one
// response, counted once by its receipt, wherever its names put it. Its
// failure names the cause and the repair, and prints both totals.
func kind42WantSpend(t *testing.T, label, cause string, got *Spend, wantMonth, wantToday bool) {
	t.Helper()
	wantTurns, wantTokens, wantUSD := 0, int64(0), 0.0
	if wantMonth {
		wantTurns, wantTokens, wantUSD = 1, 15, 1.5
	}
	wantTodayTurns, wantTodayTokens, wantTodayUSD := 0, int64(0), 0.0
	if wantToday {
		wantTodayTurns, wantTodayTokens, wantTodayUSD = wantTurns, wantTokens, wantUSD
	}
	if got == nil {
		t.Fatalf("%s: cause: %s. fix: derive the id-less key from the decoded receipt, share dedupe across the store's surfaces, and re-read old cache entries without identity, and bucket rows by their receipt timestamp, not the folder or archive day. observed: no spend; want month %d turns, %d tokens, $%.2f; today %d turns, %d tokens, $%.2f",
			label, cause, wantTurns, wantTokens, wantUSD, wantTodayTurns, wantTodayTokens, wantTodayUSD)
	}
	if got.MonthTurns != wantTurns || got.MonthTokens != wantTokens || got.MonthUSD != wantUSD ||
		got.TodayTurns != wantTodayTurns || got.TodayTokens != wantTodayTokens || got.TodayUSD != wantTodayUSD {
		t.Fatalf("%s: cause: %s. fix: derive the id-less key from the decoded receipt, share dedupe across the store's surfaces, and re-read old cache entries without identity, and bucket rows by their receipt timestamp, not the folder or archive day. observed: month %d turns, %d tokens, $%.2f; today %d turns, %d tokens, $%.2f; want month %d turns, %d tokens, $%.2f; today %d turns, %d tokens, $%.2f",
			label, cause,
			got.MonthTurns, got.MonthTokens, got.MonthUSD,
			got.TodayTurns, got.TodayTokens, got.TodayUSD,
			wantTurns, wantTokens, wantUSD,
			wantTodayTurns, wantTodayTokens, wantTodayUSD)
	}
}

// The kind 42 contract at the usage store's reader: one completed response is
// one turn wherever the store keeps it and however it spells (or omits) its
// response id. The writer accepts an absent, empty, null or non-string id, so
// the reader must name such a row by the receipt it decoded, dedupe that name
// across the flat store and every day folder, and refuse a pre-#536 cache row
// that carries no identity.
func TestKind42QuotaStoreContract(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	idForms := []struct{ name, field string }{
		{"missing response_id", ""},
		{"empty response_id", `"response_id":"",`},
		{"null response_id", `"response_id":null,`},
		{"numeric response_id", `"response_id":42,`},
	}
	days := []struct {
		name, dir, stamp string
		today            bool
	}{
		{"today", "2026-10-20", "2026-10-20T09:00:00Z", true},
		{"closed day", "2026-10-18", "2026-10-18T09:00:00Z", false},
	}
	places := []struct {
		name        string
		flat, shard bool
	}{
		{"flat only", true, false},
		{"shard only", false, true},
		{"both names", true, true},
	}
	fixture := func(t *testing.T, body []byte, dirs ...string) string {
		t.Helper()
		home, state := t.TempDir(), t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_STATE_HOME", state)
		usage := filepath.Join(state, "ccmorph", "usage")
		write := func(path string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, dir := range dirs {
			write(filepath.Join(usage, dir, "receipt.json"))
		}
		return state
	}
	for _, id := range idForms {
		for _, day := range days {
			for _, place := range places {
				t.Run(id.name+"/"+day.name+"/"+place.name, func(t *testing.T) {
					body := kind42Receipt(id.field, day.stamp)
					var dirs []string
					if place.flat {
						dirs = append(dirs, "") // flat store
					}
					if place.shard {
						dirs = append(dirs, day.dir)
					}
					fixture(t, body, dirs...)
					cause := ""
					if place.flat && place.shard {
						cause = "name aliases: one receipt sits under both the flat name and the day-folder name, and the reader counted the two names as two responses"
					} else {
						cause = "the reader missed a receipt the store holds under only one name, because it trusted a cache or a layout instead of reading the receipt"
					}
					label := id.name + ", " + day.name + ", " + place.name
					kind42WantSpend(t, label, cause, spendEntry("gw", "").Spend, true, day.today)
					// A warm reread may answer from the memo or the cache; it must
					// still answer the same one response.
					kind42WantSpend(t, label+" (warm reread)", cause, spendEntry("gw", "").Spend, true, day.today)
				})
			}
		}
	}

	// A closed day's pre-#536 cache carries a row with no identity key: one
	// cache shape is a day's row list, the other its per-file index. The reader
	// must not trust either keyless row beside the receipt it names, or the
	// same turn is counted twice.
	cacheRow := `{"p":"gw","t":"2026-10-18T09:00:00Z","n":15,"c":1.5,"pr":true}`
	cacheCases := []struct{ name, cachePath, body string }{
		{
			name:      "pre-#536 day cache",
			cachePath: "2026-10-18.json",
			body:      `{"mtime":%d,"month":%d,"rows":[` + cacheRow + `]}`,
		},
		{
			name:      "pre-#536 per-file index",
			cachePath: "2026-10-18.open.json",
			body:      `{"receipt.json":{"s":%d,"m":%d,"r":` + cacheRow + `}}`,
		},
	}
	for _, tc := range cacheCases {
		t.Run(tc.name, func(t *testing.T) {
			body := kind42Receipt("", "2026-10-18T09:00:00Z")
			state := fixture(t, body, "", "2026-10-18")
			usage := filepath.Join(state, "ccmorph", "usage")
			shard := filepath.Join(usage, "2026-10-18", "receipt.json")
			info, err := os.Stat(shard)
			if err != nil {
				t.Fatal(err)
			}
			var cache string
			if tc.name == "pre-#536 day cache" {
				dirInfo, err := os.Stat(filepath.Dir(shard))
				if err != nil {
					t.Fatal(err)
				}
				cache = fmt.Sprintf(tc.body, dirInfo.ModTime().UnixNano(), time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC).Unix())
			} else {
				cache = fmt.Sprintf(tc.body, info.Size(), info.ModTime().UnixNano())
			}
			cachePath := filepath.Join(state, "ccmorph", "quota", "spend", tc.cachePath)
			if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cachePath, []byte(cache), 0o600); err != nil {
				t.Fatal(err)
			}
			cause := "keyless cached row: a pre-#536 closed-day cache carries a row with no identity key, and the reader trusted it beside the receipt it names"
			label := tc.name + ", both names"
			kind42WantSpend(t, label, cause, spendEntry("gw", "").Spend, true, false)
			kind42WantSpend(t, label+" (warm reread)", cause, spendEntry("gw", "").Spend, true, false)
		})
	}

	// The move shards by mtime day, which can be later than the receipt's
	// stamp day. Only the stamp determines the reporting window.
	for _, boundary := range []struct {
		name, stamp, stampDay, moveDay string
		wantMonth                      bool
	}{
		{"month", "2026-09-30T23:30:00Z", "2026-09-30", "2026-10-01", false},
		{"today", "2026-10-19T23:30:00Z", "2026-10-19", "2026-10-20", true},
	} {
		for _, layout := range []struct {
			name string
			dirs []string
		}{
			{"mtime shard only", []string{boundary.moveDay}},
			{"stamp and mtime shards", []string{boundary.stampDay, boundary.moveDay}},
			{"flat and mtime shard", []string{"", boundary.moveDay}},
		} {
			t.Run("boundary/"+boundary.name+"/"+boundary.stampDay+"/"+layout.name, func(t *testing.T) {
				fixture(t, kind42Receipt("", boundary.stamp), layout.dirs...)
				cause := "the move files by mtime day, which can be after the receipt stamp; counting by folder date misbuckets the receipt across the " + boundary.name + " boundary"
				kind42WantSpend(t, layout.name, cause, spendEntry("gw", "").Spend, boundary.wantMonth, false)
				kind42WantSpend(t, layout.name+" (warm reread)", cause, spendEntry("gw", "").Spend, boundary.wantMonth, false)
			})
		}
	}
}
