package gatewayd

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/util/daemonclient"
)

// controlAPI is the daemon's private Unix control-socket HTTP surface:
// health, leases, sessions, eviction and drain. It is a separate (non-embedded)
// type so Server keeps only its daemon lifecycle surface; every route handler
// borrows the Server it serves.
type controlAPI struct{ d *Server }

func (api controlAPI) handleHealth(w http.ResponseWriter, r *http.Request) {
	d := api.d
	d.mu.Lock()
	names := make([]string, 0, len(d.pool.profiles))
	for k := range d.pool.profiles {
		names = append(names, k)
	}
	slices.Sort(names)
	h := daemonclient.DaemonHealth{
		PID:        os.Getpid(),
		Binary:     d.control.binID,
		ProxyEnv:   d.control.proxyEnv,
		Version:    d.currentVersion(),
		Supervised: d.supervised,
		Draining:   d.control.draining,
		Leases:     len(d.pool.leases),
		Profiles:   names,
	}
	path, probe := d.control.binPath, d.control.versionProbe
	d.mu.Unlock()
	// GH-2209: the file at my own path may carry a newer release than the code
	// running (upgrade in place, supervised daemon never restarted). The
	// release is asked of the binary itself — my identity only ever stamps my
	// own version, which would tie every release comparison to mtime.
	h.Outdated = d.binaryCheck.check(h.Binary, path, probe)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h)
}

func (api controlAPI) handleSessions(w http.ResponseWriter, r *http.Request) {
	d := api.d
	d.mu.Lock()
	sessions := map[string]string{}
	for _, l := range d.pool.leases {
		if l.role == daemonclient.RoleSession && l.launcherPID > 0 {
			sessions[strconv.Itoa(l.launcherPID)] = l.profile
		}
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(daemonclient.SessionsResponse{Sessions: sessions})
}

func (api controlAPI) handleEvict(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req daemonclient.EvictRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Profile == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	api.d.Evict(req.Profile)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"ok\":true}\n"))
}

func (api controlAPI) handleDrain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"ok\":true}\n"))
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	api.d.Drain()
}

func writeDrainingResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(daemonclient.DrainingHeader, "1")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte("{\"error\":\"daemon draining\",\"draining\":true}\n"))
}

func (api controlAPI) handleLease(w http.ResponseWriter, r *http.Request) {
	d := api.d
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	d.mu.Lock()
	draining := d.control.closed || d.control.draining
	d.mu.Unlock()
	if draining {
		writeDrainingResponse(w)
		return
	}
	var req daemonclient.LeaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Profile == "" {
		d.ensureIdleDaemonArmed()
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	role := daemonclient.RoleSubagent
	if req.Role == daemonclient.RoleSession {
		role = daemonclient.RoleSession
	}
	id, port, err := d.AcquireProfile(r.Context(), req.Profile, req.Model, role, req.LauncherPID)
	if err != nil {
		if errors.Is(err, errDaemonDraining) {
			writeDrainingResponse(w)
			return
		}
		d.ensureIdleDaemonArmed()
		w.Header().Set("Content-Type", "application/x-ndjson")
		var refusal *adapter.RefusalError
		refused := errors.As(err, &refusal) && refusal.Refused
		_ = json.NewEncoder(w).Encode(daemonclient.LeaseResponse{OK: false, Refused: refused, Error: err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	defer d.ReleaseLease(id)
	_ = json.NewEncoder(w).Encode(daemonclient.LeaseResponse{
		OK:         true,
		PID:        os.Getpid(),
		Port:       port,
		Supervised: d.supervised,
	})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	select {
	case <-r.Context().Done():
	case <-d.control.done:
	}
}
