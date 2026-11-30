package web

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"time"

	"github.com/dateo/phei/drivers/webpush"
	"github.com/dateo/phei/internal/config"
)

// SetWebPush wires browser push notifications.
func (s *Server) SetWebPush(d *webpush.Driver) { s.push = d }

func (s *Server) pushRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /sw.js", s.serviceWorker)
	mux.HandleFunc("GET /api/webpush", s.authed(s.pushInfo))
	mux.HandleFunc("POST /api/webpush/subscriptions", s.authed(s.pushSubscribe))
	mux.HandleFunc("DELETE /api/webpush/subscriptions/{id}", s.authed(s.pushUnsubscribe))
	mux.HandleFunc("POST /api/webpush/test", s.authed(s.pushTest))
}

// serviceWorker serves the service worker from the root, so its scope is
// the whole inbox.
func (s *Server) serviceWorker(w http.ResponseWriter, r *http.Request) {
	b, err := fs.ReadFile(static, "static/sw.js")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

func (s *Server) noPush(w http.ResponseWriter) bool {
	if s.push == nil || s.push.PublicKey() == "" {
		writeErr(w, http.StatusNotImplemented, "push notifications are not available on this server")
		return true
	}
	return false
}

// pushView is a subscription as its owner sees it.
type pushView struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Endpoint string    `json:"endpoint"`
	Created  time.Time `json:"created"`
}

// pushInfo gives the key to subscribe with, the user's browsers, and
// whether any route of theirs sends to them.
func (s *Server) pushInfo(w http.ResponseWriter, _ *http.Request, p string) {
	if s.noPush(w) {
		return
	}
	subs := []pushView{}
	for _, x := range s.push.Subscriptions(p) {
		subs = append(subs, pushView{ID: x.ID, Name: x.Name, Endpoint: x.Endpoint, Created: x.Created})
	}
	routed := false
	if u := s.cfg.User(p); u != nil {
		routed = slices.ContainsFunc(u.Routes, func(r config.Route) bool { return r.Driver == webpush.Name })
	}
	writeJSON(w, map[string]any{"publicKey": s.push.PublicKey(), "subscriptions": subs, "routed": routed})
}

// pushSubscribe takes a browser's PushSubscription (its toJSON) and a name.
func (s *Server) pushSubscribe(w http.ResponseWriter, r *http.Request, p string) {
	if s.noPush(w) {
		return
	}
	var in struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "send a PushSubscription: {\"endpoint\", \"keys\": {\"p256dh\", \"auth\"}}")
		return
	}
	sub, err := s.push.Subscribe(p, in.Endpoint, in.Keys.P256dh, in.Keys.Auth, in.Name)
	if errors.Is(err, webpush.ErrInvalid) {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		s.log.Error("push subscription not saved", "user", p, "err", err)
		writeErr(w, http.StatusInternalServerError, "the subscription could not be saved")
		return
	}
	s.log.Info("push subscription", "user", p, "id", sub.ID, "name", sub.Name)
	writeJSON(w, pushView{ID: sub.ID, Name: sub.Name, Endpoint: sub.Endpoint, Created: sub.Created})
}

func (s *Server) pushUnsubscribe(w http.ResponseWriter, r *http.Request, p string) {
	if s.noPush(w) {
		return
	}
	id := r.PathValue("id")
	if err := s.push.Unsubscribe(p, id); err != nil {
		if errors.Is(err, webpush.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, "the subscription could not be removed")
		return
	}
	s.log.Info("push subscription removed", "user", p, "id", id)
	w.WriteHeader(http.StatusNoContent)
}

// pushTest sends the user's browsers a test notification.
func (s *Server) pushTest(w http.ResponseWriter, r *http.Request, p string) {
	if s.noPush(w) {
		return
	}
	n, err := s.push.Test(r.Context(), p)
	if err != nil {
		s.log.Warn("test push failed", "user", p, "err", err)
		writeErr(w, http.StatusBadGateway, "the push service refused: "+err.Error())
		return
	}
	writeJSON(w, map[string]int{"sent": n})
}
