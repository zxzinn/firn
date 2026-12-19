package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type guestConfigFile struct {
	IdleSeconds    int      `json:"idleSeconds"`
	PollSeconds    int      `json:"pollSeconds"`
	Domain         string   `json:"domain"`
	ExemptProjects []string `json:"exemptProjects"`
}

func loadGuestConfig(path string) guestConfigFile {
	cfg := guestConfigFile{
		IdleSeconds:    900,
		PollSeconds:    15,
		Domain:         "firn.local",
		ExemptProjects: []string{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(raw, &cfg)
	if cfg.Domain == "" {
		cfg.Domain = "firn.local"
	}
	if cfg.PollSeconds < 5 {
		cfg.PollSeconds = 5
	}
	return cfg
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

func buildControlMux(engine *ReaperEngine, relay *ProxyAndDNSRelay, k3sMgr *K3sManager, hostHome string) http.Handler {
	return buildControlMuxWithManagers(engine, relay, k3sMgr, nil, nil, hostHome)
}

func buildControlMuxWithManagers(
	engine *ReaperEngine,
	relay *ProxyAndDNSRelay,
	k3sMgr *K3sManager,
	volMgr *VolumeManager,
	regCache *RegistryCache,
	hostHome string,
) http.Handler {
	if volMgr == nil {
		volMgr = NewVolumeManager(engine, defaultDockerVolumesRoot, defaultSnapshotsRoot, true)
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_, err := engine.docker.ListContainers()
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		st, err := engine.Status(time.Now())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, st)
	})

	mux.HandleFunc("/ports", func(w http.ResponseWriter, r *http.Request) {
		ports, _, err := engine.CachedPortsAndDNS(time.Now())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ports": ports})
	})

	mux.HandleFunc("/dns", func(w http.ResponseWriter, r *http.Request) {
		_, records, err := engine.CachedPortsAndDNS(time.Now())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"domain": engine.domain, "records": records})
	})

	mux.HandleFunc("/topology", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		since, _ := strconv.ParseUint(q.Get("since"), 10, 64)
		waitSec := 0
		if raw := q.Get("wait"); raw != "" {
			waitSec, _ = strconv.Atoi(raw)
		}
		if waitSec < 0 {
			waitSec = 0
		}
		if waitSec > 15 {
			waitSec = 15
		}
		topo, err := engine.WaitTopology(r.Context(), since, time.Duration(waitSec)*time.Second)
		if err != nil && r.Context().Err() == nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if r.Context().Err() != nil {
			return
		}
		writeJSON(w, http.StatusOK, topo)
	})

	mux.HandleFunc("/drop-caches", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		if err := engine.DropPageCaches(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "vmMemory": engine.vmMemoryInfo()})
	})

	mux.HandleFunc("/proxy-config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, relay.Config())
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST/GET required"})
			return
		}
		var cfg ProxyConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		relay.SetConfig(cfg)
		writeJSON(w, http.StatusOK, relay.Config())
	})

	mux.HandleFunc("/freeze/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		proj, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/freeze/"))
		q := r.URL.Query()
		reclaim := q.Get("reclaim") == "1" || q.Get("reclaim") == "true"
		dropCaches := q.Get("dropCaches") == "1" || q.Get("dropCaches") == "true" || reclaim
		res, err := engine.FreezeProject(proj, reclaim, dropCaches)
		if err != nil {
			code := http.StatusInternalServerError
			if strings.HasPrefix(err.Error(), "unknown project") {
				code = http.StatusNotFound
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/thaw/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		proj, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/thaw/"))
		target := r.URL.Query().Get("target")
		res, err := engine.ThawProjectTarget(proj, target)
		if err != nil {
			code := http.StatusInternalServerError
			if strings.HasPrefix(err.Error(), "unknown project") {
				code = http.StatusNotFound
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		var cfg guestConfigFile
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		engine.ApplyConfig(cfg.IdleSeconds, cfg.Domain, cfg.ExemptProjects)
		if k3sMgr != nil {
			k3sMgr.SetDomain(cfg.Domain)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("/k8s/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, k3sMgr.Status())
	})
	mux.HandleFunc("/k8s/enable", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		st, err := k3sMgr.Enable()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "status": st})
			return
		}
		_, _ = engine.RefreshTopology(time.Now())
		writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("/k8s/disable", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		st, err := k3sMgr.Disable()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "status": st})
			return
		}
		_, _ = engine.RefreshTopology(time.Now())
		writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("/k8s/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		keepBin := r.URL.Query().Get("keepBinary") != "0"
		st, err := k3sMgr.Reset(keepBin)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "status": st})
			return
		}
		_, _ = engine.RefreshTopology(time.Now())
		writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("/k8s/freeze", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		if err := k3sMgr.Freeze(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, k3sMgr.Status())
	})
	mux.HandleFunc("/k8s/thaw", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		if err := k3sMgr.Thaw(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, k3sMgr.Status())
	})
	mux.HandleFunc("/k8s/kubeconfig", func(w http.ResponseWriter, r *http.Request) {
		kc, err := k3sMgr.Kubeconfig()
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"kubeconfig": kc, "context": "firn"})
	})
	mux.HandleFunc("/k8s/services", func(w http.ResponseWriter, r *http.Request) {
		svcs := k3sMgr.DiscoverServices(engine.Domain())
		if svcs == nil {
			svcs = []K8sServiceInfo{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"services": svcs, "running": k3sMgr.IsRunning()})
	})
	mux.HandleFunc("/k8s/load", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		var req struct {
			Images []string `json:"images"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		out, err := k3sMgr.LoadImages(req.Images)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "output": out})
			return
		}
		_, _ = engine.RefreshTopology(time.Now())
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "images": req.Images, "output": out})
	})

	mux.HandleFunc("/machines", func(w http.ResponseWriter, r *http.Request) {
		list, err := ListLinuxMachines(engine, engine.Domain())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"machines": list})
	})
	mux.HandleFunc("/machines/create", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		var req MachineCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		m, err := CreateLinuxMachine(engine, req, hostHome)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, m)
	})
	mux.HandleFunc("/machines/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/machines/")
		name, action, ok := strings.Cut(rest, "/")
		name, _ = url.PathUnescape(name)
		if !ok || name == "" || action == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected /machines/<name>/<start|stop|delete|clone>"})
			return
		}
		if action == "clone" {
			var req struct {
				Target string `json:"target"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Target == "" {
				req.Target = r.URL.Query().Get("target")
			}
			m, err := CloneLinuxMachine(engine, name, req.Target, hostHome)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, m)
			return
		}
		if err := ControlLinuxMachine(engine, name, action); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "action": action})
	})

	mux.HandleFunc("/activity", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		var req struct {
			ActiveProjects  map[string]int `json:"activeProjects"`
			TouchedProjects []string       `json:"touchedProjects"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		engine.RecordHostActivity(req.ActiveProjects, req.TouchedProjects, time.Now())
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("/projects/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/projects/")
		proj, action, ok := strings.Cut(rest, "/")
		proj, _ = url.PathUnescape(proj)
		if !ok || proj == "" || action != "remove" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected /projects/<name>/remove"})
			return
		}
		rmVols := r.URL.Query().Get("volumes") == "1" || r.URL.Query().Get("volumes") == "true"
		res, err := engine.RemoveProject(proj, rmVols)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/volumes/snapshots", func(w http.ResponseWriter, r *http.Request) {
		list, err := volMgr.ListSnapshots()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"snapshots": list})
	})

	mux.HandleFunc("/volumes/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		var req struct {
			Volume   string `json:"volume"`
			Snapshot string `json:"snapshot"`
			Quiesce  bool   `json:"quiesce"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		info, err := volMgr.CreateSnapshot(req.Volume, req.Snapshot, req.Quiesce)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, info)
	})

	mux.HandleFunc("/volumes/clone", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		var req struct {
			Source       string `json:"source"`
			Target       string `json:"target"`
			FromSnapshot bool   `json:"fromSnapshot"`
			Quiesce      bool   `json:"quiesce"`
			Overwrite    bool   `json:"overwrite"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		res, err := volMgr.CloneVolume(req.Source, req.Target, req.FromSnapshot, req.Quiesce, req.Overwrite)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/volumes/snapshots/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST or DELETE required"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/volumes/snapshots/")
		snapName := strings.TrimSuffix(rest, "/delete")
		snapName, _ = url.PathUnescape(snapName)
		if err := volMgr.DeleteSnapshot(snapName); err != nil {
			code := http.StatusBadRequest
			if strings.Contains(err.Error(), "not found") {
				code = http.StatusNotFound
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": snapName})
	})

	mux.HandleFunc("/cache/status", func(w http.ResponseWriter, r *http.Request) {
		if regCache == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "registry cache unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, regCache.Status())
	})

	mux.HandleFunc("/cache/enable", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || regCache == nil {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		st, err := regCache.Enable()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "status": st})
			return
		}
		writeJSON(w, http.StatusOK, st)
	})

	mux.HandleFunc("/cache/disable", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || regCache == nil {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		st, err := regCache.Disable()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "status": st})
			return
		}
		writeJSON(w, http.StatusOK, st)
	})

	mux.HandleFunc("/cache/prune", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || regCache == nil {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		all := r.URL.Query().Get("all") == "1" || r.URL.Query().Get("all") == "true"
		res, err := regCache.Prune(all)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/disk/usage", func(w http.ResponseWriter, r *http.Request) {
		refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
		writeJSON(w, http.StatusOK, engine.DiskUsageWithRefresh(refresh))
	})

	mux.HandleFunc("/disk/trim", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		summary, err := engine.TrimDisk()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error(), "summary": summary})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "summary": summary, "disk": engine.DiskUsage()})
	})

	mux.HandleFunc("/disk/prune", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		all := r.URL.Query().Get("all") == "1" || r.URL.Query().Get("all") == "true"
		res, err := engine.PruneDisk(all)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/poweroff", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		go func() {
			time.Sleep(25 * time.Millisecond)
			_ = syscall.Kill(1, syscall.SIGTERM)
		}()
	})

	mux.HandleFunc("/reclaim", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		dropCaches := r.URL.Query().Get("dropCaches") != "0"
		res, err := engine.Reclaim("", dropCaches)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/reclaim/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		proj, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/reclaim/"))
		dropCaches := r.URL.Query().Get("dropCaches") != "0"
		res, err := engine.Reclaim(proj, dropCaches)
		if err != nil {
			code := http.StatusInternalServerError
			if strings.HasPrefix(err.Error(), "unknown project") {
				code = http.StatusNotFound
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	return mux
}

func main() {
	dockerSock := flag.String("docker-socket", "/var/run/docker.sock", "Docker unix socket path")
	debugSock := flag.String("socket", "/run/firn/reaper.sock", "Local unix debug socket path")
	configPath := flag.String("config", "/etc/firn/reaper.json", "Reaper config path")
	hostHome := flag.String("host-home", "", "Host home mount target")
	fsMode := flag.String("fs-mode", "firnfs", "Host filesystem mount mode (firnfs|virtiofs)")
	flag.Parse()
	go maintainGuestClock()

	cfg := loadGuestConfig(*configPath)
	docker := NewDockerClient(*dockerSock)
	engine := NewReaperEngine(docker, cfg.IdleSeconds, cfg.Domain, cfg.ExemptProjects)
	k3sMgr := NewK3sManager(cfg.Domain)
	relay := NewProxyAndDNSRelay(engine)
	volMgr := NewVolumeManager(engine, defaultDockerVolumesRoot, defaultSnapshotsRoot, true)
	regCache := NewRegistryCache(defaultRegistryCacheDir, defaultRegistryCacheListenAddr, relay, true)
	if err := regCache.Start(); err != nil {
		log.Printf("[firn-guestd] warning: registry cache startup failed: %v", err)
	} else {
		defer regCache.Stop()
	}
	engine.extraDiskUsageFn = func() (uint64, uint64) {
		return regCache.TotalBytes(), volMgr.TotalSnapshotsBytes()
	}

	var fsMount *firnFSMount
	firnfsActive := false
	if *fsMode == "firnfs" && *hostHome != "" {
		for attempt := 0; attempt < 25; attempt++ {
			m, err := startFirnFS(*hostHome, "10.89.0.1:2385")
			if err == nil {
				fsMount = m
				firnfsActive = true
				_ = os.MkdirAll("/run/firn", 0o755)
				_ = os.WriteFile("/run/firn/fs.ready", []byte("firnfs\n"), 0o644)
				break
			}
			if attempt == 24 {
				log.Printf("[firn-guestd] firnfs mount unavailable (%v); guest init will fall back to virtiofs", err)
			}
			time.Sleep(80 * time.Millisecond)
		}
	}
	if fsMount != nil {
		defer fsMount.Unmount()
	}

	engine.extraPortsFn = func() []PortMapping {
		if k3sMgr.IsEnabled() {
			return []PortMapping{{
				HostPort:      k3sDefaultAPIPort,
				GuestPort:     k3sDefaultAPIPort,
				GuestHost:     "127.0.0.1",
				Project:       "k3s",
				Service:       "kubernetes",
				ContainerName: "firn-k3s",
				ContainerIP:   "10.89.0.2",
			}}
		}
		return nil
	}
	engine.extraDNSFn = func(domain string) []DNSRecord {
		if !k3sMgr.IsRunning() {
			return nil
		}
		return k3sMgr.DiscoverDNSRecords(domain)
	}
	engine.k3sRunningFn = k3sMgr.IsRunning
	engine.capabilitiesFn = func() GuestCapabilities {
		_, kvmErr := os.Stat("/dev/kvm")
		_, driErr := os.Stat("/dev/dri")
		return GuestCapabilities{
			NestedKVM:     kvmErr == nil,
			GPUDRI:        driErr == nil,
			FirnfsActive:  firnfsActive,
			FastVirtioNet: interfaceHasIPv4("eth0", "10.89.0.2"),
			K3sRunning:    k3sMgr.IsRunning(),
		}
	}

	handler := buildControlMuxWithManagers(engine, relay, k3sMgr, volMgr, regCache, *hostHome)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go engine.WatchDockerEvents(ctx)
	k3sMgr.MaybeAutoStart()

	go func() {
		if err := StartNetstack(); err != nil {
			log.Printf("[firn-guestd] netstack warning: %v", err)
		}
	}()
	go func() {
		if err := serveShellBridge(vsockShellPort, *hostHome); err != nil {
			log.Printf("[firn-guestd] shell bridge exited: %v", err)
		}
	}()
	go func() {
		if err := serveSSHAgentBridge(guestSSHAgentSock); err != nil {
			log.Printf("[firn-guestd] ssh-agent bridge exited: %v", err)
		}
	}()
	go func() {
		if err := serveDockerBridge(2375, *dockerSock); err != nil {
			log.Printf("[firn-guestd] docker vsock bridge exited: %v", err)
		}
	}()
	go func() {
		if err := serveTunnelBridge(2377); err != nil {
			log.Printf("[firn-guestd] tcp tunnel bridge exited: %v", err)
		}
	}()
	go func() {
		if err := relay.ServeHTTPProxy("0.0.0.0:3128"); err != nil {
			log.Printf("[firn-guestd] proxy relay exited: %v", err)
		}
	}()
	go func() {
		if err := relay.ServeDNS("0.0.0.0:53"); err != nil {
			log.Printf("[firn-guestd] dns relay exited: %v", err)
		}
	}()

	vsockLn, err := ListenVsock(2376)
	if err != nil {
		log.Fatalf("[firn-guestd] failed to bind vsock:2376: %v", err)
	}
	log.Printf("[firn-guestd] control HTTP server listening on vsock:2376")
	go func() {
		if err := (&http.Server{Handler: handler}).Serve(vsockLn); err != nil {
			log.Printf("[firn-guestd] vsock http server exited: %v", err)
		}
	}()

	if *debugSock != "" {
		_ = os.MkdirAll(filepath.Dir(*debugSock), 0o755)
		_ = os.Remove(*debugSock)
		if unixLn, err := net.Listen("unix", *debugSock); err == nil {
			_ = os.Chmod(*debugSock, 0o666)
			go func() {
				_ = (&http.Server{Handler: handler}).Serve(unixLn)
			}()
		}
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	ticker := time.NewTicker(time.Duration(cfg.PollSeconds) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if _, err := engine.ReapIdleOnce(time.Now()); err != nil {
				log.Printf("[firn-guestd] idle reap error: %v", err)
			}
		}
	}
}
