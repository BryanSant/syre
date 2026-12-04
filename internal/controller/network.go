package controller

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/firewall"
	"github.com/BryanSant/syre/internal/store"
)

// AuditNetworkAccessChanged is recorded when the hub switches between loopback-only
// and all-interfaces network access.
const AuditNetworkAccessChanged = "network.access"

// NetworkRebinder rebinds the hub's HTTP listener to listenAddr (for example ":8420"
// or "127.0.0.1:8420"), persists the choice to hub.toml, and returns the bound address.
type NetworkRebinder func(listenAddr string) (boundAddr string, err error)

// SetNetworkRebinder installs the hook used by POST /api/network/access to switch
// between loopback-only and all-interfaces listening without restarting the hub.
func (s *Server) SetNetworkRebinder(fn NetworkRebinder) {
	s.cfgMu.Lock()
	s.networkRebinder = fn
	s.cfgMu.Unlock()
}

// NetworkStatus describes how this hub is currently listening and reachable.
type NetworkStatus struct {
	ListenAddr     string               `json:"listen_addr"`
	LoopbackOnly   bool                 `json:"loopback_only"`
	NetworkEnabled bool                 `json:"network_enabled"`
	CanToggle      bool                 `json:"can_toggle"`
	PublicURL      string               `json:"public_url,omitempty"`
	Candidates     []ReachableCandidate `json:"candidates"`
	Firewall       *firewall.Status     `json:"firewall,omitempty"`
}

func (s *Server) networkStatus(r *http.Request) NetworkStatus {
	s.cfgMu.RLock()
	bound := s.boundAddr
	if bound == "" {
		bound = s.cfg.ListenAddr
	}
	public := strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/")
	hasRebinder := s.networkRebinder != nil
	fwProbe := s.firewallProbe
	s.cfgMu.RUnlock()

	cands, loopbackOnly := ReachableCandidates(bound, public, requestNonLoopbackBaseURL(r))
	if cands == nil {
		cands = []ReachableCandidate{}
	}
	netEnabled := !isLoopbackListenAddr(bound)
	var fw *firewall.Status
	if netEnabled {
		_, ps, err := net.SplitHostPort(bound)
		if err == nil {
			if port, perr := strconv.Atoi(ps); perr == nil && port > 0 {
				if fwProbe != nil {
					fw = fwProbe(port)
				} else {
					exe, _ := os.Executable()
					st := firewall.Detect(exe, port)
					fw = &st
				}
			}
		}
	}
	return NetworkStatus{
		ListenAddr:     bound,
		LoopbackOnly:   loopbackOnly,
		NetworkEnabled: netEnabled,
		CanToggle:      hasRebinder && !s.auth.NoAuth(),
		PublicURL:      public,
		Candidates:     cands,
		Firewall:       fw,
	}
}

// isLoopbackListenAddr reports whether a TCP listen address is restricted to loopback.
func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// handleGetNetwork serves GET /api/network.
func (s *Server) handleGetNetwork(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.networkStatus(r))
}

// handleSetNetworkAccess serves POST /api/network/access.
func (s *Server) handleSetNetworkAccess(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Enabled && s.auth.NoAuth() {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "cannot enable network access while authentication is off (--no-auth)",
		})
		return
	}

	s.cfgMu.RLock()
	rebinder := s.networkRebinder
	bound := s.boundAddr
	if bound == "" {
		bound = s.cfg.ListenAddr
	}
	s.cfgMu.RUnlock()

	if rebinder == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "live network switching is not available for this hub",
		})
		return
	}

	_, port, err := net.SplitHostPort(bound)
	if err != nil || port == "" {
		port = "8420"
	}

	currentlyEnabled := !isLoopbackListenAddr(bound)
	if body.Enabled == currentlyEnabled {
		writeJSON(w, http.StatusOK, s.networkStatus(r))
		return
	}

	target := "127.0.0.1:" + port
	if body.Enabled {
		target = ":" + port
	}

	newBound, err := rebinder(target)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": fmt.Sprintf("could not rebind hub to %s: %v", target, err),
		})
		return
	}

	s.cfgMu.Lock()
	s.boundAddr = newBound
	s.cfg.ListenAddr = target
	s.cfgMu.Unlock()

	id := identityFrom(r.Context())
	msg := "Disabled network access (bound to " + newBound + ")"
	if body.Enabled {
		msg = "Enabled network access (bound to " + newBound + ")"
	}
	s.hub.recordAudit(withDefaultAuditActor(r.Context(), cmpOr(id.User, "system"), auditSourceREST), store.AuditEvent{
		Action:   AuditNetworkAccessChanged,
		Message:  msg,
		MetaJSON: auditMeta(map[string]any{"enabled": body.Enabled, "listen_addr": target, "bound_addr": newBound}),
	})

	writeJSON(w, http.StatusOK, s.networkStatus(r))
}
