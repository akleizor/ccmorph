package router

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

func read(path string, v any) error {
	b, err := paths.ReadRegularFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
func save(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return paths.AtomicWrite(paths.WriteIn{Path: path, Data: append(b, '\n'), Mode: 0600, Mkdir: 0700})
}

// Keep the lock on a stable inode while replacing the data atomically.
func update[T any](path string, change func(map[string]T) error) error {
	return updateWithin(path, paths.LockWait, change)
}

func updateWithin[T any](path string, wait time.Duration, change func(map[string]T) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lockPath := path + ".lock"
	f, err := paths.OpenRegularFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := paths.FlockContext(ctx, int(f.Fd()), syscall.LOCK_EX); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s: lock busy", lockPath)
		}
		return err
	}
	m := map[string]T{}
	if err = read(path, &m); err != nil {
		return err
	}
	if m == nil {
		return errors.New("expected JSON object")
	}
	if err = change(m); err != nil {
		return err
	}
	return save(path, m)
}

type record struct {
	Until    int64    `json:"until,omitempty"`
	Warm     int64    `json:"warm,omitempty"`
	Failures int      `json:"failures,omitempty"`
	Label    *Label   `json:"label,omitempty"`
	Pending  *outcome `json:"pending,omitempty"`
	Session  string   `json:"session,omitempty"`
}

const week = 7 * 86400

func changeState(now int64, fn func(map[string]record) error) error {
	return update(data("state.json"), func(m map[string]record) error {
		maps.DeleteFunc(m, func(_ string, v record) bool {
			return max(v.Warm, v.Until) < now && (v.Failures == 0 || v.Until+86400 < now)
		})
		return fn(m)
	})
}

type usage struct {
	In    int `json:"input_tokens"`
	Out   int `json:"output_tokens"`
	Write int `json:"cache_creation_input_tokens"`
	Read  int `json:"cache_read_input_tokens"`
}
type outcome struct {
	ID        string `json:"dispatch_id"`
	Attempt   int    `json:"attempt"`
	Profile   string `json:"profile"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
	Domain    string `json:"domain"`
	Tier      string `json:"tier"`
	Start     int64  `json:"ts"`
	End       int64  `json:"finished"`
	Failure   string `json:"failure,omitempty"`
	Preflight bool   `json:"preflight_rejected,omitempty"`
	provider  bool
	Usage     usage `json:",embed"`
}

func (d Decision) start(id string, attempt int) outcome {
	o := d.Pick
	return outcome{ID: id, Attempt: attempt, Profile: o.Profile, Model: o.Model, Effort: o.Effort, Domain: d.Task.Domain, Tier: d.Task.Tier, Start: time.Now().Unix()}
}
func (v outcome) settle(m map[string]record) error {
	key := v.Profile + "/" + v.Model
	switch {
	case v.provider || v.Failure == "auth" || v.Failure == "balance":
		key = v.Profile
	case v.Failure == "effort":
		key += "/" + v.Effort
	}
	s := m[key]
	switch v.Failure {
	case "aborted", "request", "refused", "budget_exceeded":
	case "":
		s.Warm, s.Failures, s.Until = v.End+300, 0, 0
		if p := m[v.Profile]; p.Failures > 0 || p.Until > 0 {
			p.Failures, p.Until = 0, 0
			m[v.Profile] = p
		}
	case "model", "effort":
		s.Until = v.End + week
	default:
		minutes := [...]int64{15, 60, 240, 1440}
		s.Until = v.End + 60*minutes[min(s.Failures, 3)]
		s.Failures++
	}
	m[key] = s
	f, err := paths.OpenRegularFile(data("outcomes.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(v)
}
func history() []outcome {
	f, _, err := paths.OpenRegular(data("outcomes.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if _, err = f.Seek(-2<<20, io.SeekEnd); err == nil {
		sc.Scan()
	}
	var rows []outcome
	for sc.Scan() {
		var v outcome
		if json.Unmarshal(sc.Bytes(), &v) == nil && v.End > 0 && v.Failure == "" && !v.Preflight {
			rows = append(rows, v)
		}
	}
	return rows
}
