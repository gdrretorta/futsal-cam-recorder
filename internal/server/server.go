// Package server exposes the web UI and its JSON API.
//
// Access: [user] any logged-in user, [users] admins and user managers,
// [admin] admins only. A browser on the PC itself (http://localhost:8080) is
// a [user] without logging in (see isLocal); logging in still works there. While no user exists, [user] endpoints are open to
// everyone (see accessRecorder). A user whose password was chosen by someone
// else can only use /api/me, /api/me/password and /api/logout until they
// change it (403 otherwise). /recordings/{name} also works without access
// when it carries the recording's share key (?k=, from the list), so a
// recording's link can be shared; a bare name is not enough, because names
// are dates and easy to guess. Recordings started before share keys existed
// still open by their bare name, as links to them were shared that way.
//
//	GET    /api/status               recorder, update and disk status; only
//	                                 {title, version, loginRequired} without access
//	POST   /api/recording/start      start recording                          [user]
//	POST   /api/recording/stop       stop recording                           [user]
//	GET    /api/recordings           list recordings, each with its share key [user]
//	DELETE /api/recordings/{name}    delete a recording (409 if protected)    [user]
//	PUT    /api/recordings/{name}/protected {protected} "não apagar" mark     [user]
//	POST   /api/recordings/{name}/cut {from, to, replace} save an excerpt (seconds;
//	                                 runs in the background) → 202 {name}     [user]
//	GET    /recordings/{name}        play (range requests) or ?download=1     [user]
//	                                 or public with ?k=<share key>
//	GET    /api/snapshot             JPEG frame from the camera (cached)      [user]
//	GET    /api/live?viewer=<id>     live view, HLS playlist; at most         [user]
//	                                 recorder.LiveMaxViewers pages at once
//	GET    /api/live/init/{gen}      live view, MP4 init section              [user]
//	GET    /api/live/seg/{seq}       live view, MP4 segment                   [user]
//	GET    /api/me                   {authRequired, user}; renews the session
//	POST   /api/login                {email, password} → session cookie
//	POST   /api/logout               end the session
//	PUT    /api/me/password          {currentPassword, password}              [account]
//	GET    /api/users                list users                               [users]
//	POST   /api/users                {email, role, password?} create a user;  [users]
//	                                 without a password, emails an invite link
//	                                 → {…user, inviteSent, inviteUrl, inviteError}
//	PUT    /api/users/{id}           {email?, role?, password?} change a user [users]
//	DELETE /api/users/{id}           delete a user                            [users]
//	POST   /api/users/{id}/invite    send a new invite link (old one stops)   [users]
//	POST   /api/invite               {token} → {email} of the invite link
//	POST   /api/invite/accept        {token, password} set the password of an
//	                                 invited user → session cookie
//	GET    /api/settings             settings (password never returned)       [admin]
//	PUT    /api/settings             save settings                            [admin]
//	POST   /api/settings/test        test camera settings, returns a JPEG     [admin]
//	POST   /api/settings/notify-test send a test email to the admins          [admin]
//	POST   /api/update/check         check for updates now                    [admin]
//	GET    /api/logs                 recent log lines                         [admin]
//	GET    /api/system               PC metrics: CPU, memory, disk, network,  [admin]
//	                                 uptime
//	GET    /api/tunnel               cloudflared versions and update state    [admin]
//	POST   /api/tunnel/update        update cloudflared now (when idle)       [admin]
package server

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gdrretorta/futsal-cam-recorder/internal/config"
	"github.com/gdrretorta/futsal-cam-recorder/internal/logging"
	"github.com/gdrretorta/futsal-cam-recorder/internal/notify"
	"github.com/gdrretorta/futsal-cam-recorder/internal/recorder"
	"github.com/gdrretorta/futsal-cam-recorder/internal/sysinfo"
	"github.com/gdrretorta/futsal-cam-recorder/internal/tunnel"
	"github.com/gdrretorta/futsal-cam-recorder/internal/updater"
)

const snapshotTTL = 5 * time.Second

// Server holds the dependencies of the HTTP handlers.
type Server struct {
	Version  string
	FFmpeg   string
	Store    *config.Store
	Recorder *recorder.Recorder
	Updater  *updater.Updater
	Tunnel   *tunnel.Updater
	Log      *logging.Logger
	Static   fs.FS
	// TrustLocal lets a browser on the PC itself use the recorder without a
	// login, as a plain user (see isLocal). Off in tests, where every request
	// comes from loopback.
	TrustLocal bool

	auth *auth

	sys sysinfo.Sampler

	probeMu    sync.Mutex // TunnelOrigin
	probeNonce string
	probeSeen  chan bool

	inviteMu sync.Mutex
	invites  []time.Time // invite emails of the last hour (inviteQuota)

	snapMu   sync.Mutex
	snapAt   time.Time
	snapData []byte
	snapErr  error
}

// Handler returns the router.
func (s *Server) Handler() http.Handler {
	var err error
	if s.auth, err = newAuth(s.Store.BaseDir()); err != nil {
		s.Log.Warn("could not save the session key; sessions will end on restart", "err", err)
	}
	user, users, admin := func(h http.HandlerFunc) http.HandlerFunc { return s.require(accessRecorder, h) },
		func(h http.HandlerFunc) http.HandlerFunc { return s.require(accessUsers, h) },
		func(h http.HandlerFunc) http.HandlerFunc { return s.require(accessAdmin, h) }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("POST /api/recording/start", user(s.start))
	mux.HandleFunc("POST /api/recording/stop", user(s.stop))
	mux.HandleFunc("GET /api/recordings", user(s.list))
	mux.HandleFunc("DELETE /api/recordings/{name}", user(s.remove))
	mux.HandleFunc("PUT /api/recordings/{name}/protected", user(s.protect))
	mux.HandleFunc("POST /api/recordings/{name}/cut", user(s.cut))
	mux.HandleFunc("GET /recordings/{name}", s.serveRecording)
	mux.HandleFunc("GET /api/snapshot", user(s.snapshot))
	mux.HandleFunc("GET /api/live", user(s.livePlaylist))
	mux.HandleFunc("GET /api/live/init/{gen}", user(s.liveInit))
	mux.HandleFunc("GET /api/live/seg/{seq}", user(s.liveSegment))
	mux.HandleFunc("GET /api/me", s.me)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("PUT /api/me/password", s.require(accessAccount, s.changeOwnPassword))
	mux.HandleFunc("GET /api/users", users(s.listUsers))
	mux.HandleFunc("POST /api/users", users(s.createUser))
	mux.HandleFunc("PUT /api/users/{id}", users(s.updateUser))
	mux.HandleFunc("DELETE /api/users/{id}", users(s.deleteUser))
	mux.HandleFunc("POST /api/users/{id}/invite", users(s.reinvite))
	mux.HandleFunc("POST /api/invite", s.checkInvite)
	mux.HandleFunc("POST /api/invite/accept", s.acceptInvite)
	mux.HandleFunc("GET /api/settings", admin(s.getSettings))
	mux.HandleFunc("PUT /api/settings", admin(s.putSettings))
	mux.HandleFunc("POST /api/settings/test", admin(s.testSettings))
	mux.HandleFunc("POST /api/settings/notify-test", admin(s.testNotify))
	mux.HandleFunc("POST /api/update/check", admin(s.checkUpdate))
	mux.HandleFunc("GET /api/logs", admin(s.logs))
	mux.HandleFunc("GET /api/system", admin(s.system))
	mux.HandleFunc("GET /api/tunnel", admin(s.tunnelStatus))
	mux.HandleFunc("POST /api/tunnel/update", admin(s.tunnelUpdate))
	mux.Handle("GET /", newStaticHandler(s.Static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		for k, v := range securityHeaders {
			h.Set(k, v)
		}
		mux.ServeHTTP(w, r)
	})
}

// securityHeaders go on every answer: the page may only load its own files
// (blob: is hls.js's player and the snapshot), and no other site may show it
// in a frame (clickjacking, mainly on the PC, where no login is needed).
var securityHeaders = map[string]string{
	"Content-Security-Policy": "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' blob: data:; " +
		"media-src 'self' blob:; worker-src 'self' blob:; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
		"form-action 'self'; frame-ancestors 'none'",
	"X-Frame-Options":        "DENY",
	"X-Content-Type-Options": "nosniff",
	"Referrer-Policy":        "same-origin",
}

type disk struct {
	Free  uint64 `json:"free"`
	Total uint64 `json:"total"`
}

// status is public, so that a page left open across an update still sees the
// new version and reloads (an error would only show "Sem ligação"). Without
// access it reveals nothing but the title and version.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	s.noteProbe(r)
	cfg := s.Store.Get()
	if u, ok := s.currentUser(r); (!ok || u.MustChangePassword) && len(cfg.Users) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"title": cfg.Title, "version": s.Version, "loginRequired": true})
		return
	}
	resp := struct {
		Title      string          `json:"title"`
		Version    string          `json:"version"`
		Configured bool            `json:"configured"`
		Recorder   recorder.Status `json:"recorder"`
		Update     updater.Status  `json:"update"`
		Disk       *disk           `json:"disk,omitempty"`
	}{
		Title:      cfg.Title,
		Version:    s.Version,
		Configured: cfg.Camera.Configured(),
		Recorder:   s.Recorder.Status(),
		Update:     s.Updater.Status(),
	}
	if free, total, err := sysinfo.Disk(existingParent(s.Store.RecordingsDir())); err == nil {
		resp.Disk = &disk{free, total}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	if err := s.Recorder.Start(); err != nil {
		code := http.StatusConflict
		if errors.Is(err, recorder.ErrNotConfigured) {
			code = http.StatusBadRequest
		}
		writeError(w, code, err)
		return
	}
	s.Log.Info("recording requested from UI", "remote", r.RemoteAddr)
	writeJSON(w, http.StatusAccepted, s.Recorder.Status())
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	if err := s.Recorder.Stop(); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	s.Log.Info("stop requested from UI", "remote", r.RemoteAddr)
	writeJSON(w, http.StatusAccepted, s.Recorder.Status())
}

// recordingDTO is a recording with the key of its share link.
type recordingDTO struct {
	recorder.Recording
	Key string `json:"key"`
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	list, err := s.Recorder.List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]recordingDTO, len(list))
	for i, rec := range list {
		out[i] = recordingDTO{rec, s.auth.shareKey(rec.Name)}
	}
	writeJSON(w, http.StatusOK, out)
}

// recordingPath validates the {name} parameter and resolves it.
func (s *Server) recordingPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if !recorder.ValidName(name) {
		writeError(w, http.StatusBadRequest, errors.New("nome de ficheiro inválido"))
		return "", false
	}
	if s.Recorder.IsActive(name) {
		writeError(w, http.StatusConflict, errors.New("esta gravação ainda está a ser processada"))
		return "", false
	}
	return filepath.Join(s.Store.RecordingsDir(), name), true
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	path, ok := s.recordingPath(w, r)
	if !ok {
		return
	}
	if s.Recorder.IsProtected(filepath.Base(path)) {
		writeError(w, http.StatusConflict, recorder.ErrProtected)
		return
	}
	if s.Recorder.Cutting() == filepath.Base(path) {
		writeError(w, http.StatusConflict, recorder.ErrCutBusy)
		return
	}
	if err := os.Remove(path); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeError(w, code, err)
		return
	}
	s.Log.Info("recording deleted", "file", filepath.Base(path), "remote", r.RemoteAddr)
	w.WriteHeader(http.StatusNoContent)
}

// protect sets or clears the "não apagar" mark of a recording.
func (s *Server) protect(w http.ResponseWriter, r *http.Request) {
	path, ok := s.recordingPath(w, r)
	if !ok {
		return
	}
	var body struct {
		Protected bool `json:"protected"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if err := s.Recorder.SetProtected(filepath.Base(path), body.Protected); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeError(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"protected": body.Protected})
}

// cut saves part of a recording as a new one, optionally replacing it.
func (s *Server) cut(w http.ResponseWriter, r *http.Request) {
	path, ok := s.recordingPath(w, r)
	if !ok {
		return
	}
	var body struct {
		From    float64 `json:"from"`
		To      float64 `json:"to"`
		Replace bool    `json:"replace"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	sec := func(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }
	if body.From < 0 || body.To > 48*3600 {
		writeError(w, http.StatusBadRequest, recorder.ErrCutRange)
		return
	}
	name, err := s.Recorder.Cut(filepath.Base(path), sec(body.From), sec(body.To), body.Replace)
	if err != nil {
		code := http.StatusConflict
		switch {
		case errors.Is(err, os.ErrNotExist):
			code = http.StatusNotFound
		case errors.Is(err, recorder.ErrCutRange):
			code = http.StatusBadRequest
		}
		writeError(w, code, err)
		return
	}
	s.Log.Info("cut requested", "file", filepath.Base(path), "excerpt", name, "replace", body.Replace, "remote", r.RemoteAddr)
	writeJSON(w, http.StatusAccepted, map[string]string{"name": name})
}

// serveRecording plays a recording for whoever has access, or for anyone with
// its share link.
func (s *Server) serveRecording(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if k := r.URL.Query().Get("k"); s.auth.openByName(name) || (k != "" && hmac.Equal([]byte(k), []byte(s.auth.shareKey(name)))) {
		s.sendRecording(w, r)
		return
	}
	s.require(accessRecorder, s.sendRecording)(w, r)
}

func (s *Server) sendRecording(w http.ResponseWriter, r *http.Request) {
	path, ok := s.recordingPath(w, r)
	if !ok {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("download") != "" {
		w.Header().Set("Content-Disposition", `attachment; filename="`+st.Name()+`"`)
	}
	w.Header().Set("Content-Type", "video/mp4")
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	// One ffmpeg at a time; everyone else shares the cached frame.
	s.snapMu.Lock()
	if time.Since(s.snapAt) > snapshotTTL {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		s.snapData, s.snapErr = s.Recorder.Snapshot(ctx)
		cancel()
		s.snapAt = time.Now()
	}
	data, err := s.snapData, s.snapErr
	s.snapMu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// settingsDTO is the wire format of the settings. The camera password is
// write-only: GET reports hasPassword, PUT keeps the stored one when
// password is null/absent.
type settingsDTO struct {
	Title  string `json:"title"`
	Camera struct {
		Host        string  `json:"host"`
		Port        int     `json:"port"`
		Path        string  `json:"path"`
		CheckHost   string  `json:"checkHost"`
		User        string  `json:"user"`
		Password    *string `json:"password,omitempty"`
		HasPassword bool    `json:"hasPassword"`
	} `json:"camera"`
	RecordingsDir string `json:"recordingsDir"`
	RetentionDays int    `json:"retentionDays"`
	AutoUpdate    bool   `json:"autoUpdate"`
	Tunnel        struct {
		AutoUpdate bool `json:"autoUpdate"`
	} `json:"tunnel"`
	// The Resend API key is write-only, like the camera password.
	Notify struct {
		From               string  `json:"from"`
		SiteURL            string  `json:"siteUrl"`
		LongRecordingHours int     `json:"longRecordingHours"`
		CameraDownMinutes  int     `json:"cameraDownMinutes"`
		LowDiskGB          int     `json:"lowDiskGB"`
		APIKey             *string `json:"apiKey,omitempty"`
		HasAPIKey          bool    `json:"hasApiKey"`
	} `json:"notify"`
}

func toDTO(c config.Config) settingsDTO {
	var d settingsDTO
	d.Title = c.Title
	d.Camera.Host, d.Camera.Port, d.Camera.Path, d.Camera.User = c.Camera.Host, c.Camera.Port, c.Camera.Path, c.Camera.User
	d.Camera.CheckHost = c.Camera.CheckHost
	d.Camera.HasPassword = c.Camera.Password != ""
	d.RecordingsDir, d.RetentionDays, d.AutoUpdate = c.RecordingsDir, c.RetentionDays, c.AutoUpdate
	d.Notify.From, d.Notify.SiteURL, d.Notify.LongRecordingHours = c.Notify.From, c.Notify.SiteURL, c.Notify.LongRecordingHours
	d.Notify.CameraDownMinutes, d.Notify.LowDiskGB = c.Notify.CameraDownMinutes, c.Notify.LowDiskGB
	d.Notify.HasAPIKey = c.Notify.ResendAPIKey != ""
	d.Tunnel.AutoUpdate = c.Tunnel.AutoUpdate
	return d
}

// apply merges the DTO into the current settings. Fields only editable in
// config.json (port, ffmpegPath, camera.url) and the users are kept.
func (d settingsDTO) apply(c config.Config) config.Config {
	c.Title = d.Title
	pw := c.Camera.Password
	if d.Camera.Password != nil {
		pw = *d.Camera.Password
	}
	c.Camera = config.Camera{Host: d.Camera.Host, Port: d.Camera.Port, Path: d.Camera.Path, User: d.Camera.User, Password: pw, URL: c.Camera.URL, CheckHost: d.Camera.CheckHost}
	c.RecordingsDir, c.RetentionDays, c.AutoUpdate = d.RecordingsDir, d.RetentionDays, d.AutoUpdate
	key := c.Notify.ResendAPIKey
	if d.Notify.APIKey != nil {
		key = *d.Notify.APIKey
	}
	c.Notify = config.Notify{ResendAPIKey: key, From: d.Notify.From, SiteURL: d.Notify.SiteURL, LongRecordingHours: d.Notify.LongRecordingHours,
		CameraDownMinutes: d.Notify.CameraDownMinutes, LowDiskGB: d.Notify.LowDiskGB}
	c.Tunnel.AutoUpdate = d.Tunnel.AutoUpdate // serviceName is file only
	return c
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, toDTO(s.Store.Get()))
}

func (s *Server) readSettings(w http.ResponseWriter, r *http.Request) (settingsDTO, config.Config, bool) {
	var d settingsDTO
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&d); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("pedido inválido"))
		return d, config.Config{}, false
	}
	cfg := d.apply(s.Store.Get())
	if err := cfg.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return d, cfg, false
	}
	return d, cfg, true
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	d, _, ok := s.readSettings(w, r)
	if !ok {
		return
	}
	// Applied inside Edit so that users changed meanwhile are kept.
	var cfg config.Config
	if err := s.Store.Edit(func(c *config.Config) error {
		*c = d.apply(*c)
		cfg = *c
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := os.MkdirAll(s.Store.RecordingsDir(), 0o755); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("definições guardadas, mas não foi possível criar a pasta de gravações: "+err.Error()))
		return
	}
	s.snapMu.Lock()
	s.snapAt = time.Time{} // camera may have changed
	s.snapMu.Unlock()
	s.Log.Info("settings updated", "remote", r.RemoteAddr)
	writeJSON(w, http.StatusOK, toDTO(cfg))
}

func (s *Server) testSettings(w http.ResponseWriter, r *http.Request) {
	_, cfg, ok := s.readSettings(w, r)
	if !ok {
		return
	}
	url := cfg.Camera.StreamURL()
	if url == "" {
		writeError(w, http.StatusBadRequest, recorder.ErrNotConfigured)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	img, err := recorder.SnapshotURL(ctx, s.FFmpeg, url)
	if err != nil {
		writeError(w, http.StatusBadGateway, errors.New(recorder.Explain(err.Error(), cfg.Camera.CheckHost)))
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(img)
}

// testNotify sends a test email to the admins with the settings in the form,
// saved or not.
func (s *Server) testNotify(w http.ResponseWriter, r *http.Request) {
	_, cfg, ok := s.readSettings(w, r)
	if !ok {
		return
	}
	email := notify.TestEmail(cfg)
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := notify.Send(ctx, cfg.Notify, email); err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, notify.ErrNotConfigured) {
			code = http.StatusBadRequest
		}
		writeError(w, code, err)
		return
	}
	s.Log.Info("test email sent", "to", strings.Join(email.To, ", "))
	writeJSON(w, http.StatusOK, map[string][]string{"to": email.To})
}

// tunnelStatus also refreshes the versions in the background when they are
// more than an hour old, so the settings page shows current ones.
// system reports the PC's metrics. Only OS counters are read, so the page
// can poll it while a recording runs.
func (s *Server) system(w http.ResponseWriter, r *http.Request) {
	resp := struct {
		sysinfo.Metrics
		Disk *disk `json:"disk,omitempty"`
	}{Metrics: s.sys.Read()}
	if free, total, err := sysinfo.Disk(existingParent(s.Store.RecordingsDir())); err == nil {
		resp.Disk = &disk{free, total}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) tunnelStatus(w http.ResponseWriter, r *http.Request) {
	st := s.Tunnel.Status()
	if st.State == "idle" && time.Since(st.LastCheck) > time.Hour {
		go s.Tunnel.Refresh(context.Background())
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) tunnelUpdate(w http.ResponseWriter, r *http.Request) {
	if err := s.Tunnel.UpdateNow(); err != nil {
		code := http.StatusConflict
		if errors.Is(err, tunnel.ErrUnsupported) {
			code = http.StatusBadRequest
		}
		writeError(w, code, err)
		return
	}
	s.Log.Info("cloudflared update requested from UI", "remote", r.RemoteAddr)
	writeJSON(w, http.StatusAccepted, s.Tunnel.Status())
}

func (s *Server) checkUpdate(w http.ResponseWriter, r *http.Request) {
	s.Updater.CheckNow()
	writeJSON(w, http.StatusAccepted, s.Updater.Status())
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Log.Recent())
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// existingParent walks up until it finds a directory that exists, so disk
// usage can be reported even before the recordings folder is created.
func existingParent(dir string) string {
	for {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}
