package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gdrretorta/futsal-cam-recorder/internal/config"
	"github.com/gdrretorta/futsal-cam-recorder/internal/logging"
	"github.com/gdrretorta/futsal-cam-recorder/internal/notify"
	"github.com/gdrretorta/futsal-cam-recorder/internal/recorder"
	"github.com/gdrretorta/futsal-cam-recorder/internal/tunnel"
	"github.com/gdrretorta/futsal-cam-recorder/internal/updater"
	"github.com/gdrretorta/futsal-cam-recorder/web"
)

func newTestServer(t *testing.T) (*httptest.Server, *config.Store) {
	t.Helper()
	return newServer(t, false)
}

func newServer(t *testing.T, trustLocal bool) (*httptest.Server, *config.Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Get()
	cfg.Camera = config.Camera{Host: "cam", Port: 554, Path: "live", User: "admin", Password: "secret"}
	if err := store.Update(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddUser(adminEmail, config.RoleAdmin, adminPassword, false); err != nil {
		t.Fatal(err)
	}
	log := logging.Discard()
	rec := recorder.New("ffmpeg", func() (string, string) {
		return store.Get().Camera.StreamURL(), store.RecordingsDir()
	}, filepath.Join(dir, "state"), log.Logger)
	upd := updater.New(updater.Options{Current: "dev", Log: log.Logger, Enabled: func() bool { return false }})
	tun := &tunnel.Updater{Service: tunnel.NewService("Cloudflared"), Config: store.Get, Log: log.Logger} // unsupported off Windows
	s := &Server{Version: "test", Store: store, Recorder: rec, Updater: upd, Tunnel: tun, Log: log, Static: web.FS, TrustLocal: trustLocal}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, store
}

const (
	adminEmail    = "admin@example.com"
	adminPassword = "correct horse"
)

// client keeps cookies, like a browser.
func client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

// adminClient returns a client logged in as admin.
func adminClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	return loginClient(t, srv, adminEmail, adminPassword)
}

// loginClient returns a client logged in as the given user.
func loginClient(t *testing.T, srv *httptest.Server, email, password string) *http.Client {
	t.Helper()
	c := client()
	if resp, body := doWith(t, c, "POST", srv.URL+"/api/login", `{"email":"`+email+`","password":"`+password+`"}`); resp.StatusCode != 200 {
		t.Fatalf("login %s = %d %s", email, resp.StatusCode, body)
	}
	return c
}

func do(t *testing.T, method, url, body string) (*http.Response, string) {
	t.Helper()
	return doWith(t, http.DefaultClient, method, url, body)
}

func doWith(t *testing.T, c *http.Client, method, url, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp, b.String()
}

func TestSettingsPasswordIsWriteOnly(t *testing.T) {
	srv, store := newTestServer(t)
	c := adminClient(t, srv)
	do := func(t *testing.T, method, url, body string) (*http.Response, string) {
		return doWith(t, c, method, url, body)
	}

	_, body := do(t, "GET", srv.URL+"/api/settings", "")
	if strings.Contains(body, "secret") || strings.Contains(body, "pbkdf2") || !strings.Contains(body, `"hasPassword":true`) {
		t.Fatalf("GET /api/settings leaked or hid password state: %s", body)
	}

	// Saving without a password field keeps the stored one.
	var dto map[string]any
	json.Unmarshal([]byte(body), &dto)
	dto["title"] = "Futsal"
	payload, _ := json.Marshal(dto)
	if resp, body := do(t, "PUT", srv.URL+"/api/settings", string(payload)); resp.StatusCode != 200 {
		t.Fatalf("PUT = %d %s", resp.StatusCode, body)
	}
	if got := store.Get(); got.Camera.Password != "secret" || got.Title != "Futsal" || len(got.Users) != 1 {
		t.Fatalf("after PUT: %+v", got)
	}

	// An explicit password replaces it.
	dto["camera"].(map[string]any)["password"] = "new"
	dto["camera"].(map[string]any)["checkHost"] = "192.168.1.11"
	payload, _ = json.Marshal(dto)
	do(t, "PUT", srv.URL+"/api/settings", string(payload))
	if got := store.Get().Camera; got.Password != "new" || got.CheckHost != "192.168.1.11" {
		t.Fatalf("camera = %+v, want password new and checkHost 192.168.1.11", got)
	}

	// Invalid settings are rejected.
	dto["camera"].(map[string]any)["port"] = 70000
	payload, _ = json.Marshal(dto)
	if resp, _ := do(t, "PUT", srv.URL+"/api/settings", string(payload)); resp.StatusCode != 400 {
		t.Fatalf("invalid port accepted: %d", resp.StatusCode)
	}
}

func TestRecordingsEndpoints(t *testing.T) {
	srv, store := newTestServer(t)
	dir := store.RecordingsDir()
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "2099-10-29_150000.mp4"), []byte("video"), 0o644)
	os.WriteFile(filepath.Join(store.BaseDir(), "secret.mp4"), []byte("outside"), 0o644)
	c := adminClient(t, srv)
	do := func(t *testing.T, method, url, body string) (*http.Response, string) {
		return doWith(t, c, method, url, body)
	}

	if resp, _ := doWith(t, client(), "GET", srv.URL+"/api/recordings", ""); resp.StatusCode != 401 {
		t.Fatalf("list without login = %d, want 401", resp.StatusCode)
	}
	_, body := do(t, "GET", srv.URL+"/api/recordings", "")
	if !strings.Contains(body, "2099-10-29_150000.mp4") {
		t.Fatalf("list = %s", body)
	}

	// The shared link (with the key from the list) works without logging in;
	// the bare name, easy to guess, doesn't.
	var list []struct{ Name, Key string }
	json.Unmarshal([]byte(body), &list)
	if len(list) != 1 || len(list[0].Key) != 32 {
		t.Fatalf("list has no share key: %s", body)
	}
	link := srv.URL + "/recordings/2099-10-29_150000.mp4"
	if resp, body := doWith(t, client(), "GET", link+"?k="+list[0].Key, ""); resp.StatusCode != 200 || body != "video" {
		t.Fatalf("shared link = %d %q", resp.StatusCode, body)
	}
	for _, q := range []string{"", "?k=" + strings.Repeat("0", 32)} {
		if resp, _ := doWith(t, client(), "GET", link+q, ""); resp.StatusCode != 401 {
			t.Fatalf("link %q without login = %d, want 401", q, resp.StatusCode)
		}
	}
	// Recordings from before share keys existed still open by name: links
	// to them were shared that way.
	os.WriteFile(filepath.Join(dir, "2020-01-01_120000.mp4"), []byte("old"), 0o644)
	if resp, body := doWith(t, client(), "GET", srv.URL+"/recordings/2020-01-01_120000.mp4", ""); resp.StatusCode != 200 || body != "old" {
		t.Fatalf("old link = %d %q, want 200", resp.StatusCode, body)
	}
	// A key only opens its own recording.
	if resp, _ := doWith(t, client(), "GET", srv.URL+"/recordings/2099-10-29_150001.mp4?k="+list[0].Key, ""); resp.StatusCode != 401 {
		t.Fatalf("key of another recording = %d, want 401", resp.StatusCode)
	}
	resp, body := do(t, "GET", srv.URL+"/recordings/2099-10-29_150000.mp4?download=1", "")
	if resp.StatusCode != 200 || body != "video" || !strings.Contains(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("download = %d %q %v", resp.StatusCode, body, resp.Header)
	}

	for _, path := range []string{"/recordings/..%2Fsecret.mp4", "/api/recordings/..%2Fsecret.mp4"} {
		method := "GET"
		if strings.HasPrefix(path, "/api") {
			method = "DELETE"
		}
		if resp, _ := do(t, method, srv.URL+path, ""); resp.StatusCode != 400 {
			t.Errorf("%s %s = %d, want 400", method, path, resp.StatusCode)
		}
	}
	if _, err := os.Stat(filepath.Join(store.BaseDir(), "secret.mp4")); err != nil {
		t.Fatal("file outside recordings dir was touched")
	}

	// Cuts check the range and the file before starting.
	if resp, _ := do(t, "POST", srv.URL+"/api/recordings/2099-10-29_150000.mp4/cut", `{"from":10,"to":5}`); resp.StatusCode != 400 {
		t.Fatalf("cut with end before start = %d, want 400", resp.StatusCode)
	}
	if resp, _ := do(t, "POST", srv.URL+"/api/recordings/2026-01-01_000000.mp4/cut", `{"from":0,"to":5}`); resp.StatusCode != 404 {
		t.Fatalf("cut of a missing file = %d, want 404", resp.StatusCode)
	}

	// A protected recording can't be deleted until the mark is removed.
	if resp, body := do(t, "PUT", srv.URL+"/api/recordings/2099-10-29_150000.mp4/protected", `{"protected":true}`); resp.StatusCode != 200 || body != `{"protected":true}`+"\n" {
		t.Fatalf("protect = %d %s", resp.StatusCode, body)
	}
	if _, body := do(t, "GET", srv.URL+"/api/recordings", ""); !strings.Contains(body, `"protected":true`) {
		t.Fatalf("list after protect = %s", body)
	}
	if resp, body := do(t, "DELETE", srv.URL+"/api/recordings/2099-10-29_150000.mp4", ""); resp.StatusCode != 409 || !strings.Contains(body, "protegida") {
		t.Fatalf("delete protected = %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, "PUT", srv.URL+"/api/recordings/2026-01-01_000000.mp4/protected", `{"protected":true}`); resp.StatusCode != 404 {
		t.Fatalf("protect missing = %d, want 404", resp.StatusCode)
	}
	if resp, _ := do(t, "PUT", srv.URL+"/api/recordings/2099-10-29_150000.mp4/protected", `{"protected":false}`); resp.StatusCode != 200 {
		t.Fatalf("unprotect = %d", resp.StatusCode)
	}
	if resp, _ := do(t, "DELETE", srv.URL+"/api/recordings/2099-10-29_150000.mp4", ""); resp.StatusCode != 204 {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	if resp, _ := do(t, "DELETE", srv.URL+"/api/recordings/2099-10-29_150000.mp4", ""); resp.StatusCode != 404 {
		t.Fatalf("second delete = %d, want 404", resp.StatusCode)
	}
}

func TestStatusAndStatic(t *testing.T) {
	srv, _ := newTestServer(t)
	// Without login, only what a page needs to reload after an update.
	resp, body := do(t, "GET", srv.URL+"/api/status", "")
	if resp.StatusCode != 200 || body != `{"loginRequired":true,"title":"Futsal Cam Recorder","version":"test"}`+"\n" {
		t.Fatalf("anonymous status = %d %s", resp.StatusCode, body)
	}
	c := adminClient(t, srv)
	resp, body = doWith(t, c, "GET", srv.URL+"/api/status", "")
	if resp.StatusCode != 200 || !strings.Contains(body, `"state":"idle"`) || !strings.Contains(body, `"configured":true`) {
		t.Fatalf("status = %d %s", resp.StatusCode, body)
	}
	resp, body = do(t, "GET", srv.URL+"/", "")
	if resp.StatusCode != 200 || !strings.Contains(body, "<title>") {
		t.Fatalf("index = %d", resp.StatusCode)
	}
	if resp, _ := doWith(t, c, "POST", srv.URL+"/api/recording/stop", ""); resp.StatusCode != 409 {
		t.Fatalf("stop while idle = %d, want 409", resp.StatusCode)
	}
}

// addUser creates a user directly in the store and logs it in.
func addUser(t *testing.T, srv *httptest.Server, store *config.Store, email string, role config.Role) (config.User, *http.Client) {
	t.Helper()
	u, err := store.AddUser(email, role, "password "+email, false)
	if err != nil {
		t.Fatal(err)
	}
	return u, loginClient(t, srv, email, "password "+email)
}

// The live view's playing path is covered in recorder/live_test.go, with a
// real ffmpeg. Here: the answers when there is nothing to play.
func TestLiveEndpoints(t *testing.T) {
	srv, _ := newTestServer(t)
	c := adminClient(t, srv)
	if resp, _ := doWith(t, c, "GET", srv.URL+"/api/live", ""); resp.StatusCode != 400 {
		t.Errorf("playlist without a viewer id = %d, want 400", resp.StatusCode)
	}
	for _, path := range []string{"/api/live/init/7", "/api/live/seg/42", "/api/live/seg/x"} {
		resp, body := doWith(t, c, "GET", srv.URL+path, "")
		if resp.StatusCode != 404 || resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(body, "já não existe") {
			t.Errorf("%s = %d %q %s, want an uncached 404", path, resp.StatusCode, resp.Header.Get("Cache-Control"), body)
		}
	}
}

func TestAccessByRole(t *testing.T) {
	srv, store := newTestServer(t)
	_, manager := addUser(t, srv, store, "manager@example.com", config.RoleUserManager)
	_, user := addUser(t, srv, store, "user@example.com", config.RoleUser)
	clients := map[string]*http.Client{"anon": client(), "user": user, "manager": manager, "admin": adminClient(t, srv)}

	// Expected status per client: anon, user, manager, admin. 0 = "allowed"
	// (anything but 401/403: the handler ran).
	const ok = 0
	for _, c := range []struct {
		method, path string
		want         [4]int
	}{
		{"GET", "/api/recordings", [4]int{401, ok, ok, ok}},
		{"POST", "/api/recording/stop", [4]int{401, ok, ok, ok}},
		{"DELETE", "/api/recordings/2026-01-01_000000.mp4", [4]int{401, ok, ok, ok}},
		{"PUT", "/api/recordings/2026-01-01_000000.mp4/protected", [4]int{401, ok, ok, ok}},
		{"POST", "/api/recordings/2026-01-01_000000.mp4/cut", [4]int{401, ok, ok, ok}},
		{"GET", "/api/snapshot", [4]int{401, ok, ok, ok}},
		{"GET", "/api/live", [4]int{401, ok, ok, ok}},
		{"GET", "/api/live/init/1", [4]int{401, ok, ok, ok}},
		{"GET", "/api/live/seg/1", [4]int{401, ok, ok, ok}},
		{"GET", "/recordings/2099-01-01_000000.mp4", [4]int{401, ok, ok, ok}},
		{"GET", "/api/users", [4]int{401, 403, ok, ok}},
		{"POST", "/api/users", [4]int{401, 403, ok, ok}},
		{"PUT", "/api/users/x", [4]int{401, 403, ok, ok}},
		{"DELETE", "/api/users/x", [4]int{401, 403, ok, ok}},
		{"GET", "/api/settings", [4]int{401, 403, 403, ok}},
		{"PUT", "/api/settings", [4]int{401, 403, 403, ok}},
		{"POST", "/api/settings/test", [4]int{401, 403, 403, ok}},
		{"POST", "/api/settings/notify-test", [4]int{401, 403, 403, ok}},
		{"POST", "/api/update/check", [4]int{401, 403, 403, ok}},
		{"GET", "/api/logs", [4]int{401, 403, 403, ok}},
		{"GET", "/api/tunnel", [4]int{401, 403, 403, ok}},
		{"GET", "/api/system", [4]int{401, 403, 403, ok}},
		{"POST", "/api/tunnel/update", [4]int{401, 403, 403, ok}},
		{"PUT", "/api/me/password", [4]int{401, ok, ok, ok}},
	} {
		for i, who := range []string{"anon", "user", "manager", "admin"} {
			resp, body := doWith(t, clients[who], c.method, srv.URL+c.path, `{}`)
			got := resp.StatusCode
			if c.want[i] == ok && got != 401 && got != 403 {
				continue
			}
			if got != c.want[i] {
				t.Errorf("%s %s as %s = %d %s", c.method, c.path, who, got, body)
			}
		}
	}

	// A forged cookie is rejected.
	req, _ := http.NewRequest("GET", srv.URL+"/api/recordings", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "x.99999999999.deadbeef"})
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("forged cookie = %d, want 401", resp.StatusCode)
	}

	if _, body := doWith(t, clients["anon"], "GET", srv.URL+"/api/me", ""); body != `{"authRequired":true,"user":null}`+"\n" {
		t.Errorf("me (anon) = %s", body)
	}
	_, body := doWith(t, manager, "GET", srv.URL+"/api/me", "")
	if !strings.Contains(body, `"email":"manager@example.com","role":"userManager"`) {
		t.Errorf("me (manager) = %s", body)
	}
}

func TestUserManagement(t *testing.T) {
	srv, store := newTestServer(t)
	admin := adminClient(t, srv)
	adminUser := store.Get().Users[0]
	mgrUser, manager := addUser(t, srv, store, "manager@example.com", config.RoleUserManager)
	plain, plainClient := addUser(t, srv, store, "user@example.com", config.RoleUser)

	// The list never contains password hashes.
	_, body := doWith(t, manager, "GET", srv.URL+"/api/users", "")
	if strings.Contains(body, "pbkdf2") || strings.Contains(body, "asswordHash") || strings.Count(body, `"id"`) != 3 {
		t.Fatalf("list = %s", body)
	}

	// A user manager can't create, promote to, edit or delete admins or user
	// managers: only plain users.
	otherMgrUser, _ := addUser(t, srv, store, "other@example.com", config.RoleUserManager)
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/users", `{"email":"x@example.com","role":"admin","password":"password12"}`},
		{"POST", "/api/users", `{"email":"x@example.com","role":"userManager","password":"password12"}`},
		{"PUT", "/api/users/" + plain.ID, `{"role":"admin"}`},
		{"PUT", "/api/users/" + plain.ID, `{"role":"userManager"}`},
		{"PUT", "/api/users/" + mgrUser.ID, `{"role":"admin"}`},
		{"PUT", "/api/users/" + otherMgrUser.ID, `{"password":"hijacked!!!"}`},
		{"PUT", "/api/users/" + otherMgrUser.ID, `{"role":"user"}`},
		{"DELETE", "/api/users/" + otherMgrUser.ID, ``},
		{"PUT", "/api/users/" + adminUser.ID, `{"password":"hijacked!!!"}`},
		{"DELETE", "/api/users/" + adminUser.ID, ``},
	} {
		if resp, body := doWith(t, manager, c.method, srv.URL+c.path, c.body); resp.StatusCode != 403 {
			t.Errorf("manager %s %s %s = %d %s, want 403", c.method, c.path, c.body, resp.StatusCode, body)
		}
	}
	if _, err := store.Authenticate(adminEmail, adminPassword); err != nil {
		t.Fatal("admin password changed by a user manager")
	}
	if _, err := store.Authenticate("x@example.com", "password12"); err == nil {
		t.Fatal("user manager created a privileged user")
	}

	// But can manage plain users.
	resp, body := doWith(t, manager, "POST", srv.URL+"/api/users", `{"email":"New@Example.com","role":"user","password":"password12"}`)
	if resp.StatusCode != 201 || !strings.Contains(body, `"email":"new@example.com"`) || !strings.Contains(body, `"mustChangePassword":true`) {
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	var created userDTO
	json.Unmarshal([]byte(body), &created)
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"email":"new@example.com","role":"user","password":"password12"}`, 409},
		{`{"email":"bad","role":"user","password":"password12"}`, 400},
		{`{"email":"b@example.com","role":"user","password":"short"}`, 400},
		{`{"email":"b@example.com","role":"boss","password":"password12"}`, 400},
	} {
		if resp, body := doWith(t, manager, "POST", srv.URL+"/api/users", c.body); resp.StatusCode != c.want {
			t.Errorf("create %s = %d %s, want %d", c.body, resp.StatusCode, body, c.want)
		}
	}
	if resp, body := doWith(t, manager, "PUT", srv.URL+"/api/users/"+created.ID, `{"email":"renamed@example.com","password":""}`); resp.StatusCode != 200 || !strings.Contains(body, `"email":"renamed@example.com"`) {
		t.Fatalf("edit = %d %s", resp.StatusCode, body)
	}
	if _, err := store.Authenticate("renamed@example.com", "password12"); err != nil {
		t.Fatal("empty password in update must keep the old one")
	}
	// The admin can promote to user manager.
	if resp, body := doWith(t, admin, "PUT", srv.URL+"/api/users/"+created.ID, `{"role":"userManager"}`); resp.StatusCode != 200 || !strings.Contains(body, `"role":"userManager"`) {
		t.Fatalf("admin promote = %d %s", resp.StatusCode, body)
	}

	// Nobody can delete themselves.
	if resp, _ := doWith(t, manager, "DELETE", srv.URL+"/api/users/"+mgrUser.ID, ""); resp.StatusCode != 403 {
		t.Errorf("delete self = %d, want 403", resp.StatusCode)
	}
	// The last admin can't be demoted, even by itself.
	if resp, _ := doWith(t, admin, "PUT", srv.URL+"/api/users/"+adminUser.ID, `{"role":"user"}`); resp.StatusCode != 409 {
		t.Errorf("demote last admin = %d, want 409", resp.StatusCode)
	}

	// A role change applies at once to existing sessions.
	if resp, _ := doWith(t, plainClient, "GET", srv.URL+"/api/users", ""); resp.StatusCode != 403 {
		t.Fatal("user reached the users page")
	}
	doWith(t, admin, "PUT", srv.URL+"/api/users/"+plain.ID, `{"role":"userManager"}`)
	if resp, _ := doWith(t, plainClient, "GET", srv.URL+"/api/users", ""); resp.StatusCode != 200 {
		t.Errorf("after promotion = %d, want 200", resp.StatusCode)
	}
	// A password reset by someone else logs the user out and makes them
	// change it at the next login; a deleted user is logged out too.
	if _, body := doWith(t, admin, "PUT", srv.URL+"/api/users/"+plain.ID, `{"password":"another password"}`); !strings.Contains(body, `"mustChangePassword":true`) {
		t.Errorf("reset by admin = %s, want mustChangePassword", body)
	}
	if resp, _ := doWith(t, plainClient, "GET", srv.URL+"/api/recordings", ""); resp.StatusCode != 401 {
		t.Errorf("after password reset = %d, want 401", resp.StatusCode)
	}
	// Your own password can't be set from the users page: that would skip
	// the current password that /api/me/password asks for.
	if resp, _ := doWith(t, admin, "PUT", srv.URL+"/api/users/"+adminUser.ID, `{"password":"`+adminPassword+`!"}`); resp.StatusCode != 403 {
		t.Errorf("own password from the users page = %d, want 403", resp.StatusCode)
	}
	if _, err := store.Authenticate(adminEmail, adminPassword); err != nil {
		t.Errorf("own password changed anyway: %v", err)
	}
	// Your own email and role can still be edited there.
	if resp, body := doWith(t, admin, "PUT", srv.URL+"/api/users/"+adminUser.ID, `{"email":"`+adminEmail+`"}`); resp.StatusCode != 200 {
		t.Errorf("own email = %d %s", resp.StatusCode, body)
	}
	if resp, _ := doWith(t, admin, "DELETE", srv.URL+"/api/users/"+mgrUser.ID, ""); resp.StatusCode != 204 {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	if resp, _ := doWith(t, manager, "GET", srv.URL+"/api/recordings", ""); resp.StatusCode != 401 {
		t.Errorf("deleted user's session = %d, want 401", resp.StatusCode)
	}
	if resp, _ := doWith(t, admin, "DELETE", srv.URL+"/api/users/"+mgrUser.ID, ""); resp.StatusCode != 404 {
		t.Errorf("delete twice = %d, want 404", resp.StatusCode)
	}
}

// A user whose password was chosen by someone else can do nothing but change
// it, and must pick a different one.
func TestMustChangePassword(t *testing.T) {
	srv, _ := newTestServer(t)
	admin := adminClient(t, srv)
	if resp, body := doWith(t, admin, "POST", srv.URL+"/api/users", `{"email":"new@example.com","role":"user","password":"temporary1"}`); resp.StatusCode != 201 {
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	c := loginClient(t, srv, "new@example.com", "temporary1")
	if _, body := doWith(t, c, "GET", srv.URL+"/api/me", ""); !strings.Contains(body, `"mustChangePassword":true`) {
		t.Fatalf("me = %s", body)
	}
	if _, body := doWith(t, c, "GET", srv.URL+"/api/status", ""); !strings.Contains(body, `"loginRequired":true`) {
		t.Errorf("status before change = %s, want the public one", body)
	}
	for _, r := range []struct{ method, path string }{{"GET", "/api/recordings"}, {"POST", "/api/recording/start"}, {"GET", "/api/snapshot"}} {
		if resp, body := doWith(t, c, r.method, srv.URL+r.path, ""); resp.StatusCode != 403 || !strings.Contains(body, "mudar a palavra-passe") {
			t.Errorf("%s %s before change = %d %s, want 403", r.method, r.path, resp.StatusCode, body)
		}
	}
	if resp, _ := doWith(t, c, "PUT", srv.URL+"/api/me/password", `{"currentPassword":"temporary1","password":"temporary1"}`); resp.StatusCode != 400 {
		t.Errorf("same password = %d, want 400", resp.StatusCode)
	}
	if resp, body := doWith(t, c, "PUT", srv.URL+"/api/me/password", `{"currentPassword":"temporary1","password":"my own pass"}`); resp.StatusCode != 204 {
		t.Fatalf("change = %d %s", resp.StatusCode, body)
	}
	if resp, _ := doWith(t, c, "GET", srv.URL+"/api/recordings", ""); resp.StatusCode != 200 {
		t.Errorf("after change = %d, want 200", resp.StatusCode)
	}
	if _, body := doWith(t, c, "GET", srv.URL+"/api/me", ""); !strings.Contains(body, `"mustChangePassword":false`) {
		t.Errorf("me after change = %s", body)
	}
}

func TestLoginLockoutAndPasswordChange(t *testing.T) {
	srv, _ := newTestServer(t)
	c := client()
	for i := 0; i < maxFailures; i++ {
		if resp, _ := doWith(t, c, "POST", srv.URL+"/api/login", `{"email":"`+adminEmail+`","password":"wrong"}`); resp.StatusCode != 401 {
			t.Fatalf("wrong password = %d, want 401", resp.StatusCode)
		}
	}
	if resp, _ := doWith(t, c, "POST", srv.URL+"/api/login", `{"email":"`+adminEmail+`","password":"`+adminPassword+`"}`); resp.StatusCode != 429 {
		t.Fatalf("login after lockout = %d, want 429", resp.StatusCode)
	}

	// Changing the own password needs the current one, logs out other
	// sessions but keeps this one.
	srv2, _ := newTestServer(t)
	a, b := adminClient(t, srv2), adminClient(t, srv2)
	if resp, body := doWith(t, a, "PUT", srv2.URL+"/api/me/password", `{"currentPassword":"`+adminPassword+`","password":"short"}`); resp.StatusCode != 400 {
		t.Fatalf("weak password = %d %s, want 400", resp.StatusCode, body)
	}
	if resp, _ := doWith(t, a, "PUT", srv2.URL+"/api/me/password", `{"currentPassword":"wrong","password":"a new password"}`); resp.StatusCode != 400 {
		t.Fatalf("wrong current password = %d, want 400", resp.StatusCode)
	}
	if resp, _ := doWith(t, a, "PUT", srv2.URL+"/api/me/password", `{"currentPassword":"`+adminPassword+`","password":"a new password"}`); resp.StatusCode != 204 {
		t.Fatalf("change password = %d", resp.StatusCode)
	}
	if resp, _ := doWith(t, a, "GET", srv2.URL+"/api/settings", ""); resp.StatusCode != 200 {
		t.Errorf("own session after change = %d, want 200", resp.StatusCode)
	}
	if resp, _ := doWith(t, b, "GET", srv2.URL+"/api/settings", ""); resp.StatusCode != 401 {
		t.Errorf("other session after change = %d, want 401", resp.StatusCode)
	}

	// Logout ends the session.
	doWith(t, a, "POST", srv2.URL+"/api/logout", "")
	if resp, _ := doWith(t, a, "GET", srv2.URL+"/api/settings", ""); resp.StatusCode != 401 {
		t.Errorf("after logout = %d, want 401", resp.StatusCode)
	}
}

func TestSessionSurvivesRestart(t *testing.T) {
	srv, store := newTestServer(t)
	c := adminClient(t, srv)
	resp, _ := doWith(t, c, "GET", srv.URL+"/api/me", "")
	var renewed *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			renewed = ck
		}
	}
	if renewed == nil || renewed.MaxAge != int(sessionDuration.Seconds()) {
		t.Errorf("session not renewed for 7 days: %+v", renewed)
	}

	// A restart (or update) builds a new handler; the key is read back from disk.
	restarted := &Server{Version: "test", Store: store, Log: logging.Discard(), Static: web.FS}
	srv2 := httptest.NewServer(restarted.Handler())
	t.Cleanup(srv2.Close)
	if resp, body := doWith(t, c, "GET", srv2.URL+"/api/logs", ""); resp.StatusCode != 200 {
		t.Fatalf("logs after restart = %d %s, want 200", resp.StatusCode, body)
	}
	if info, err := os.Stat(filepath.Join(store.BaseDir(), sessionKeyFile)); err != nil || info.Size() == 0 {
		t.Fatalf("session key not saved: %v", err)
	}
}

// Without any user (fresh install), the recorder stays open as before 2.7 so
// an automatic update never locks anyone out; settings stay closed.
func TestOpenModeWithoutUsers(t *testing.T) {
	srv, store := newTestServer(t)
	cfg := store.Get()
	cfg.Users = nil
	store.Update(cfg)
	if resp, body := do(t, "GET", srv.URL+"/api/status", ""); resp.StatusCode != 200 || !strings.Contains(body, `"recorder"`) {
		t.Fatalf("status = %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, "GET", srv.URL+"/api/recordings", ""); resp.StatusCode != 200 {
		t.Fatalf("recordings = %d, want 200", resp.StatusCode)
	}
	if _, body := do(t, "GET", srv.URL+"/api/me", ""); body != `{"authRequired":false,"user":null}`+"\n" {
		t.Fatalf("me = %s", body)
	}
	if resp, body := do(t, "POST", srv.URL+"/api/login", `{"email":"a@b.pt","password":"x"}`); resp.StatusCode != 403 || !strings.Contains(body, "add-user") {
		t.Fatalf("login with no users = %d %s", resp.StatusCode, body)
	}
	for _, path := range []string{"/api/settings", "/api/users", "/api/logs"} {
		if resp, _ := do(t, "GET", srv.URL+path, ""); resp.StatusCode != 401 {
			t.Errorf("%s with no users = %d, want 401", path, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "PUT", srv.URL+"/api/me/password", `{"password":"password12"}`); resp.StatusCode != 401 {
		t.Errorf("me/password with no users = %d, want 401", resp.StatusCode)
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Cf-Connecting-Ip", "1.2.3.4")
	r.RemoteAddr = "127.0.0.1:5000"
	if got := clientIP(r); got != "1.2.3.4" {
		t.Errorf("via tunnel = %q", got)
	}
	r.RemoteAddr = "192.168.1.50:5000"
	if got := clientIP(r); got != "192.168.1.50" {
		t.Errorf("LAN client with forged header = %q", got)
	}
}

// The page (or the manifest) must reference every asset by a content hash so that no cache
// (Cloudflare kept serving the 1.x style.css) can serve another version.
func TestStaticAssetsAreVersioned(t *testing.T) {
	srv, _ := newTestServer(t)
	resp, page := do(t, "GET", srv.URL+"/", "")
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("index Cache-Control = %q, want no-store", cc)
	}
	// Some icons are only referenced by the manifest.
	refs := page + manifestBody(t, srv)
	for _, name := range assets {
		data, err := fs.ReadFile(web.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		if rewritten[name] {
			data = []byte(manifestBody(t, srv))
		}
		sum := sha256.Sum256(data)
		url := name + "?v=" + hex.EncodeToString(sum[:6])
		if !strings.Contains(refs, `"`+url+`"`) {
			t.Errorf("neither index.html nor the manifest reference %s", url)
		}
		if strings.Contains(refs, `"`+name+`"`) {
			t.Errorf("unversioned reference to %s", name)
		}
		resp, body := do(t, "GET", srv.URL+"/"+url, "")
		if resp.StatusCode != 200 || body != string(data) {
			t.Errorf("GET %s = %d", url, resp.StatusCode)
		}
		if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Errorf("%s Cache-Control = %q, want immutable", url, cc)
		}
		if resp, _ := do(t, "GET", srv.URL+"/"+name+"?v=stale", ""); resp.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s with a stale hash must not be cached long", name)
		}
	}
	if resp, _ := do(t, "GET", srv.URL+"/style.css", ""); !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/css") {
		t.Errorf("style.css Content-Type = %q", resp.Header.Get("Content-Type"))
	}
}

// manifestBody returns the web app manifest as the page references it.
func manifestBody(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, page := do(t, "GET", srv.URL+"/", "")
	i := strings.Index(page, `href="manifest.webmanifest?v=`)
	if i < 0 {
		t.Fatal("index.html does not link the manifest")
	}
	url := page[i+len(`href="`):]
	url = url[:strings.Index(url, `"`)]
	resp, body := do(t, "GET", srv.URL+"/"+url, "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s = %d", url, resp.StatusCode)
	}
	return body
}

// The app can be installed on a phone: the manifest and the icons load
// without logging in, and the manifest references the icons by hash.
func TestWebAppManifest(t *testing.T) {
	srv, _ := newTestServer(t)
	_, page := do(t, "GET", srv.URL+"/", "")
	for _, want := range []string{`rel="manifest"`, `rel="apple-touch-icon" href="apple-touch-icon.png?v=`} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html lacks %s", want)
		}
	}
	body := manifestBody(t, srv)
	var m struct {
		StartURL string `json:"start_url"`
		Display  string `json:"display"`
		Icons    []struct {
			Src, Sizes, Purpose string
		} `json:"icons"`
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("manifest is not JSON: %v\n%s", err, body)
	}
	if m.StartURL != "./" || m.Display != "standalone" || len(m.Icons) == 0 {
		t.Errorf("manifest = %+v", m)
	}
	var big, maskable bool
	for _, icon := range m.Icons {
		if !strings.Contains(icon.Src, "?v=") {
			t.Errorf("icon %s is not versioned", icon.Src)
		}
		resp, _ := do(t, "GET", srv.URL+"/"+icon.Src, "")
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
			t.Errorf("GET %s = %d %s", icon.Src, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		big = big || icon.Sizes == "512x512"
		maskable = maskable || icon.Purpose == "maskable"
	}
	if !big || !maskable {
		t.Errorf("manifest needs a 512x512 icon and a maskable one: %+v", m.Icons)
	}
	if resp, _ := do(t, "GET", srv.URL+"/manifest.webmanifest", ""); resp.Header.Get("Content-Type") != "application/manifest+json" {
		t.Errorf("manifest Content-Type = %q", resp.Header.Get("Content-Type"))
	}
}

// The Resend API key is write-only, and the test email goes to the admins
// with the settings of the form.
func TestNotifySettings(t *testing.T) {
	var sent map[string]any
	resend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer re_secret" {
			w.WriteHeader(401)
			w.Write([]byte(`{"message":"API key is invalid"}`))
			return
		}
		json.NewDecoder(r.Body).Decode(&sent)
		w.Write([]byte(`{"id":"1"}`))
	}))
	defer resend.Close()
	old := notify.ResendURL
	notify.ResendURL = resend.URL
	defer func() { notify.ResendURL = old }()

	srv, store := newTestServer(t)
	addUser(t, srv, store, "user@example.com", config.RoleUser)
	c := adminClient(t, srv)
	_, body := doWith(t, c, "GET", srv.URL+"/api/settings", "")
	if !strings.Contains(body, `"longRecordingHours":3`) || !strings.Contains(body, `"cameraDownMinutes":5`) || !strings.Contains(body, `"lowDiskGB":20`) || !strings.Contains(body, `"hasApiKey":false`) {
		t.Fatalf("defaults = %s", body)
	}
	var dto map[string]any
	json.Unmarshal([]byte(body), &dto)
	n := dto["notify"].(map[string]any)
	n["apiKey"], n["from"], n["siteUrl"], n["longRecordingHours"] = "re_wrong", "Gravador <g@retorta.com>", "https://futsal.retorta.com/", 4
	n["cameraDownMinutes"], n["lowDiskGB"] = 10, 50
	payload, _ := json.Marshal(dto)

	// The test uses the form, saved or not, and reports Resend's error.
	if resp, body := doWith(t, c, "POST", srv.URL+"/api/settings/notify-test", string(payload)); resp.StatusCode != 502 || !strings.Contains(body, "API key is invalid") {
		t.Fatalf("test with a bad key = %d %s", resp.StatusCode, body)
	}
	n["apiKey"] = "re_secret"
	payload, _ = json.Marshal(dto)
	if resp, body := doWith(t, c, "POST", srv.URL+"/api/settings/notify-test", string(payload)); resp.StatusCode != 200 || body != `{"to":["admin@example.com"]}`+"\n" {
		t.Fatalf("test = %d %s", resp.StatusCode, body)
	}
	if sent["from"] != "Gravador <g@retorta.com>" {
		t.Errorf("sent = %v", sent)
	}
	if store.Get().Notify.ResendAPIKey != "" {
		t.Fatal("the test saved the settings")
	}

	if resp, body := doWith(t, c, "PUT", srv.URL+"/api/settings", string(payload)); resp.StatusCode != 200 {
		t.Fatalf("save = %d %s", resp.StatusCode, body)
	}
	got := store.Get().Notify
	if got.ResendAPIKey != "re_secret" || got.SiteURL != "https://futsal.retorta.com" || got.LongRecordingHours != 4 || got.CameraDownMinutes != 10 || got.LowDiskGB != 50 {
		t.Fatalf("saved = %+v", got)
	}
	_, body = doWith(t, c, "GET", srv.URL+"/api/settings", "")
	if strings.Contains(body, "re_secret") || !strings.Contains(body, `"hasApiKey":true`) {
		t.Fatalf("key leaked or hidden: %s", body)
	}
	// Saving without the key keeps it.
	delete(n, "apiKey")
	payload, _ = json.Marshal(dto)
	doWith(t, c, "PUT", srv.URL+"/api/settings", string(payload))
	if store.Get().Notify.ResendAPIKey != "re_secret" {
		t.Fatal("key lost when saving without it")
	}
	for _, bad := range []map[string]any{{"from": "not an address"}, {"siteUrl": "futsal.retorta.com"}, {"longRecordingHours": -1}} {
		for k, v := range bad {
			old := n[k]
			n[k] = v
			payload, _ = json.Marshal(dto)
			if resp, _ := doWith(t, c, "PUT", srv.URL+"/api/settings", string(payload)); resp.StatusCode != 400 {
				t.Errorf("%s = %v accepted: %d", k, v, resp.StatusCode)
			}
			n[k] = old
		}
	}
}

func TestIsLocal(t *testing.T) {
	for _, c := range []struct {
		name, method, remote, host string
		headers                    map[string]string
		want                       bool
	}{
		{"browser on the PC", "GET", "127.0.0.1:5000", "localhost:8080", nil, true},
		{"by IP", "GET", "127.0.0.1:5000", "127.0.0.1:8080", nil, true},
		{"IPv6", "GET", "[::1]:5000", "[::1]:8080", nil, true},
		{"same-page change", "POST", "127.0.0.1:5000", "localhost:8080", map[string]string{"Origin": "http://localhost:8080", "Sec-Fetch-Site": "same-origin"}, true},
		{"curl on the PC", "POST", "127.0.0.1:5000", "localhost:8080", nil, true},
		// cloudflared also connects from loopback.
		{"through the tunnel", "GET", "127.0.0.1:5000", "futsal.retorta.com", map[string]string{"Cf-Connecting-Ip": "1.2.3.4"}, false},
		{"tunnel with a localhost Host", "GET", "127.0.0.1:5000", "localhost:8080", map[string]string{"Cf-Connecting-Ip": "1.2.3.4"}, false},
		{"tunnel without Cf-Connecting-Ip", "GET", "127.0.0.1:5000", "futsal.retorta.com", nil, false},
		{"tunnel, Cf-Ray only", "GET", "127.0.0.1:5000", "localhost:8080", map[string]string{"Cf-Ray": "abc"}, false},
		{"LAN", "GET", "192.168.1.20:5000", "192.168.1.10:8080", nil, false},
		{"DNS rebinding", "GET", "127.0.0.1:5000", "evil.example.com", nil, false},
		{"other site's form (CSRF)", "POST", "127.0.0.1:5000", "localhost:8080", map[string]string{"Origin": "https://evil.example.com"}, false},
		{"other site, no Origin", "POST", "127.0.0.1:5000", "localhost:8080", map[string]string{"Sec-Fetch-Site": "cross-site"}, false},
	} {
		r := httptest.NewRequest(c.method, "/api/settings", nil)
		r.RemoteAddr, r.Host = c.remote, c.host
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		if got := isLocal(r); got != c.want {
			t.Errorf("%s: isLocal = %v, want %v", c.name, got, c.want)
		}
	}
}

// On the PC itself (TrustLocal), the browser is a plain user without logging
// in: the recorder works, the settings and users still need an admin login.
func TestLocalAccess(t *testing.T) {
	local, _ := newServer(t, true)
	anon := client()
	if _, body := doWith(t, anon, "GET", local.URL+"/api/me", ""); !strings.Contains(body, `"local":true`) || !strings.Contains(body, `"role":"user"`) {
		t.Fatalf("me on the PC = %s", body)
	}
	if resp, body := doWith(t, anon, "GET", local.URL+"/api/recordings", ""); resp.StatusCode != 200 {
		t.Fatalf("recordings on the PC = %d %s", resp.StatusCode, body)
	}
	if resp, _ := doWith(t, anon, "GET", local.URL+"/api/status", ""); resp.StatusCode != 200 {
		t.Fatalf("status on the PC = %d", resp.StatusCode)
	}
	for _, r := range []struct{ method, path string }{
		{"GET", "/api/settings"}, {"PUT", "/api/settings"}, {"GET", "/api/users"}, {"POST", "/api/users"}, {"GET", "/api/logs"}, {"GET", "/api/system"}, {"POST", "/api/update/check"},
	} {
		if resp, _ := doWith(t, anon, r.method, local.URL+r.path, `{"email":"evil@x.pt","role":"admin","password":"password12"}`); resp.StatusCode != 403 {
			t.Errorf("%s %s on the PC without login = %d, want 403", r.method, r.path, resp.StatusCode)
		}
	}
	if resp, _ := doWith(t, anon, "PUT", local.URL+"/api/me/password", `{"currentPassword":"x","password":"password12"}`); resp.StatusCode != 400 {
		t.Errorf("me/password on the PC = %d, want 400", resp.StatusCode)
	}

	// The same request through the tunnel needs a login.
	req, _ := http.NewRequest("GET", local.URL+"/api/recordings", nil)
	req.Header.Set("Cf-Connecting-Ip", "1.2.3.4")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("through the tunnel = %d, want 401", resp.StatusCode)
	}
	// Another web page open on the PC can't use the recorder (CSRF).
	req, _ = http.NewRequest("POST", local.URL+"/api/recording/stop", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("cross-site change = %d, want 401", resp.StatusCode)
	}

	// An admin can still log in on the PC, and then is an admin.
	admin := loginClient(t, local, adminEmail, adminPassword)
	if resp, _ := doWith(t, admin, "GET", local.URL+"/api/settings", ""); resp.StatusCode != 200 {
		t.Errorf("settings after login on the PC = %d, want 200", resp.StatusCode)
	}
	if _, body := doWith(t, admin, "GET", local.URL+"/api/me", ""); strings.Contains(body, `"local"`) || !strings.Contains(body, `"role":"admin"`) {
		t.Errorf("me after login on the PC = %s", body)
	}
	// Logging out goes back to the local user.
	doWith(t, admin, "POST", local.URL+"/api/logout", "")
	if resp, _ := doWith(t, admin, "GET", local.URL+"/api/settings", ""); resp.StatusCode != 403 {
		t.Errorf("settings after logout on the PC = %d, want 403", resp.StatusCode)
	}
}

func TestTunnelEndpoints(t *testing.T) {
	srv, store := newTestServer(t)
	c := adminClient(t, srv)
	if resp, body := doWith(t, c, "GET", srv.URL+"/api/tunnel", ""); resp.StatusCode != 200 || !strings.Contains(body, `"state"`) {
		t.Fatalf("status = %d %s", resp.StatusCode, body)
	}
	// Off Windows there is no cloudflared service to update.
	if resp, body := doWith(t, c, "POST", srv.URL+"/api/tunnel/update", ""); resp.StatusCode != 400 || !strings.Contains(body, "Windows") {
		t.Fatalf("update = %d %s", resp.StatusCode, body)
	}
	// The weekly update is a setting, on by default.
	_, body := doWith(t, c, "GET", srv.URL+"/api/settings", "")
	if !strings.Contains(body, `"tunnel":{"autoUpdate":true}`) {
		t.Fatalf("settings = %s", body)
	}
	body = strings.Replace(body, `"tunnel":{"autoUpdate":true}`, `"tunnel":{"autoUpdate":false}`, 1)
	if resp, b := doWith(t, c, "PUT", srv.URL+"/api/settings", body); resp.StatusCode != 200 {
		t.Fatalf("save = %d %s", resp.StatusCode, b)
	}
	if store.Get().Tunnel.AutoUpdate {
		t.Fatal("autoUpdate not saved")
	}
}

func TestSystemMetrics(t *testing.T) {
	srv, _ := newTestServer(t)
	resp, body := doWith(t, adminClient(t, srv), "GET", srv.URL+"/api/system", "")
	if resp.StatusCode != 200 {
		t.Fatalf("system = %d %s", resp.StatusCode, body)
	}
	var m struct {
		CPUs           int `json:"cpus"`
		ProcessSeconds *int64
		Disk           *struct{ Free, Total uint64 }
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if m.CPUs < 1 || m.ProcessSeconds == nil || m.Disk == nil || m.Disk.Total == 0 {
		t.Errorf("system = %s", body)
	}
}

// A user created without a password gets an email with a link to choose it.
func TestInvite(t *testing.T) {
	var sent []map[string]any
	resend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		sent = append(sent, m)
		w.Write([]byte(`{"id":"1"}`))
	}))
	defer resend.Close()
	old := notify.ResendURL
	notify.ResendURL = resend.URL
	defer func() { notify.ResendURL = old }()

	srv, store := newTestServer(t)
	admin := adminClient(t, srv)
	_, manager := addUser(t, srv, store, "manager@example.com", config.RoleUserManager)

	// Without email settings the user is still created, and whoever invited
	// gets the link to send it another way.
	resp, body := doWith(t, manager, "POST", srv.URL+"/api/users", `{"email":"first@example.com","role":"user"}`)
	var first inviteDTO
	json.Unmarshal([]byte(body), &first)
	if resp.StatusCode != 201 || first.InviteSent || first.InviteError == "" || !strings.HasPrefix(first.InviteURL, srv.URL+"/#convite=") || !first.InvitePending {
		t.Fatalf("invite without email = %d %s", resp.StatusCode, body)
	}

	cfg := store.Get()
	cfg.Notify.ResendAPIKey, cfg.Notify.From, cfg.Notify.SiteURL = "re_key", "Gravador <g@retorta.com>", "https://futsal.retorta.com"
	if err := store.Update(cfg); err != nil {
		t.Fatal(err)
	}
	resp, body = doWith(t, manager, "POST", srv.URL+"/api/users", `{"email":"New@Example.com","role":"user"}`)
	var inv inviteDTO
	json.Unmarshal([]byte(body), &inv)
	if resp.StatusCode != 201 || !inv.InviteSent || !strings.HasPrefix(inv.InviteURL, "https://futsal.retorta.com/#convite=") {
		t.Fatalf("invite = %d %s", resp.StatusCode, body)
	}
	if len(sent) != 1 || fmt.Sprint(sent[0]["to"]) != "[new@example.com]" || !strings.Contains(sent[0]["text"].(string), inv.InviteURL) {
		t.Fatalf("email = %v", sent)
	}
	token := strings.TrimPrefix(inv.InviteURL, "https://futsal.retorta.com/#convite=")
	data, _ := os.ReadFile(filepath.Join(store.BaseDir(), "config.json"))
	if strings.Contains(string(data), token) {
		t.Fatal("config.json holds the invite token")
	}
	// A user manager can't invite more than a plain user.
	if resp, _ := doWith(t, manager, "POST", srv.URL+"/api/users", `{"email":"boss@example.com","role":"admin"}`); resp.StatusCode != 403 {
		t.Errorf("manager invites admin = %d, want 403", resp.StatusCode)
	}

	// Until the invite is accepted there is no password to log in with.
	if resp, _ := doWith(t, client(), "POST", srv.URL+"/api/login", `{"email":"new@example.com","password":""}`); resp.StatusCode != 401 {
		t.Errorf("login before accepting = %d, want 401", resp.StatusCode)
	}
	if resp, body := do(t, "POST", srv.URL+"/api/invite", `{"token":"`+token+`"}`); resp.StatusCode != 200 || body != `{"email":"new@example.com"}`+"\n" {
		t.Errorf("check = %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, "POST", srv.URL+"/api/invite", `{"token":"wrong"}`); resp.StatusCode != 410 {
		t.Errorf("check wrong token = %d, want 410", resp.StatusCode)
	}
	c := client()
	if resp, _ := doWith(t, c, "POST", srv.URL+"/api/invite/accept", `{"token":"`+token+`","password":"short"}`); resp.StatusCode != 400 {
		t.Errorf("accept short password = %d, want 400", resp.StatusCode)
	}
	if resp, body := doWith(t, c, "POST", srv.URL+"/api/invite/accept", `{"token":"`+token+`","password":"my own pass"}`); resp.StatusCode != 200 || !strings.Contains(body, `"mustChangePassword":false`) {
		t.Fatalf("accept = %d %s", resp.StatusCode, body)
	}
	if resp, _ := doWith(t, c, "GET", srv.URL+"/api/recordings", ""); resp.StatusCode != 200 {
		t.Errorf("after accepting = %d, want 200 (logged in)", resp.StatusCode)
	}
	loginClient(t, srv, "new@example.com", "my own pass")
	if resp, _ := do(t, "POST", srv.URL+"/api/invite/accept", `{"token":"`+token+`","password":"taken over"}`); resp.StatusCode != 410 {
		t.Errorf("accept twice = %d, want 410", resp.StatusCode)
	}
	if resp, _ := doWith(t, manager, "POST", srv.URL+"/api/users/"+inv.ID+"/invite", ""); resp.StatusCode != 409 {
		t.Errorf("invite again after accepting = %d, want 409", resp.StatusCode)
	}

	// Inviting again replaces the link.
	resp, body = doWith(t, manager, "POST", srv.URL+"/api/users/"+first.ID+"/invite", "")
	var again inviteDTO
	json.Unmarshal([]byte(body), &again)
	if resp.StatusCode != 200 || !again.InviteSent || again.InviteURL == first.InviteURL {
		t.Fatalf("invite again = %d %s", resp.StatusCode, body)
	}
	oldToken := first.InviteURL[strings.Index(first.InviteURL, "=")+1:]
	if resp, _ := do(t, "POST", srv.URL+"/api/invite", `{"token":"`+oldToken+`"}`); resp.StatusCode != 410 {
		t.Errorf("old link = %d, want 410", resp.StatusCode)
	}
	// A user manager can't invite an admin's pending user manager again.
	_, body = doWith(t, admin, "POST", srv.URL+"/api/users", `{"email":"mgr2@example.com","role":"userManager"}`)
	var mgr2 inviteDTO
	json.Unmarshal([]byte(body), &mgr2)
	if resp, _ := doWith(t, manager, "POST", srv.URL+"/api/users/"+mgr2.ID+"/invite", ""); resp.StatusCode != 403 {
		t.Errorf("manager reinvites user manager = %d, want 403", resp.StatusCode)
	}
}

// loginFrom tries a login as if through the tunnel from ip.
func loginFrom(t *testing.T, srv *httptest.Server, ip, password string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/api/login", strings.NewReader(`{"email":"`+adminEmail+`","password":"`+password+`"}`))
	req.Header.Set("Cf-Connecting-Ip", ip)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestLockoutSpreadOverAddresses(t *testing.T) {
	// One IPv6 /64 counts as one address.
	srv, _ := newTestServer(t)
	for i := 0; i < maxFailures; i++ {
		loginFrom(t, srv, fmt.Sprintf("2001:db8:1:2::%x", i+1), "wrong")
	}
	if got := loginFrom(t, srv, "2001:db8:1:2::ffff", adminPassword); got != 429 {
		t.Errorf("same /64 after %d failures = %d, want 429", maxFailures, got)
	}
	if got := loginFrom(t, srv, "2001:db8:1:3::1", adminPassword); got != 200 {
		t.Errorf("another /64 = %d, want 200", got)
	}

	// Guesses at one account from many addresses lock the account.
	srv, _ = newTestServer(t)
	for i := 0; i < maxAccountFailures; i++ {
		loginFrom(t, srv, fmt.Sprintf("10.0.0.%d", i+1), "wrong")
	}
	if got := loginFrom(t, srv, "10.0.1.1", adminPassword); got != 429 {
		t.Errorf("account after %d failures = %d, want 429", maxAccountFailures, got)
	}
}

func TestLogoutRevokesCopiedCookie(t *testing.T) {
	srv, store := newTestServer(t)
	c := adminClient(t, srv)
	u, _ := url.Parse(srv.URL)
	stolen := c.Jar.Cookies(u)
	doWith(t, c, "POST", srv.URL+"/api/logout", "")

	replay := func(srv *httptest.Server) int {
		req, _ := http.NewRequest("GET", srv.URL+"/api/settings", nil)
		for _, ck := range stolen {
			req.AddCookie(ck)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := replay(srv); got != 401 {
		t.Errorf("cookie copied before logout = %d, want 401", got)
	}
	// Also after a restart (same folder, new server).
	log := logging.Discard()
	s := &Server{Version: "test", Store: store, Recorder: recorder.New("ffmpeg", func() (string, string) { return "", store.RecordingsDir() }, filepath.Join(store.BaseDir(), "state"), log.Logger),
		Updater: updater.New(updater.Options{Current: "dev", Log: log.Logger, Enabled: func() bool { return false }}), Log: log, Static: web.FS}
	srv2 := httptest.NewServer(s.Handler())
	defer srv2.Close()
	if got := replay(srv2); got != 401 {
		t.Errorf("cookie copied before logout, after restart = %d, want 401", got)
	}
	// Other sessions of the same user are untouched.
	if resp, _ := doWith(t, adminClient(t, srv2), "GET", srv2.URL+"/api/settings", ""); resp.StatusCode != 200 {
		t.Errorf("new session = %d, want 200", resp.StatusCode)
	}
}

func TestInviteLimit(t *testing.T) {
	srv, _ := newTestServer(t)
	admin := adminClient(t, srv)
	for i := 0; i < maxInvitesPerHour; i++ {
		if resp, body := doWith(t, admin, "POST", srv.URL+"/api/users", fmt.Sprintf(`{"email":"u%d@example.com","role":"user"}`, i)); resp.StatusCode != 201 {
			t.Fatalf("invite %d = %d %s", i, resp.StatusCode, body)
		}
	}
	if resp, _ := doWith(t, admin, "POST", srv.URL+"/api/users", `{"email":"one-too-many@example.com","role":"user"}`); resp.StatusCode != 429 {
		t.Errorf("invite over the limit = %d, want 429", resp.StatusCode)
	}
}

func TestSecurityHeaders(t *testing.T) {
	srv, _ := newTestServer(t)
	for _, path := range []string{"/", "/api/status", "/api/settings", "/style.css"} {
		resp, _ := do(t, "GET", srv.URL+path, "")
		for k, v := range securityHeaders {
			if resp.Header.Get(k) != v {
				t.Errorf("%s: %s = %q", path, k, resp.Header.Get(k))
			}
		}
	}
}

func TestTunnelOrigin(t *testing.T) {
	srv, store := newTestServer(t)
	s := &Server{Store: store}
	if _, err := s.TunnelOrigin(context.Background()); err == nil {
		t.Error("no site address: want an error")
	}
	// The "public site" is another server: the request never reaches s.
	cfg := store.Get()
	cfg.Notify.SiteURL = srv.URL
	store.Update(cfg)
	if _, err := s.TunnelOrigin(context.Background()); err == nil {
		t.Error("site served by another app: want an error")
	}
	// The site is s itself, reached over loopback (httptest).
	self := httptest.NewServer(http.HandlerFunc(s.status))
	defer self.Close()
	cfg.Notify.SiteURL = self.URL
	store.Update(cfg)
	s.Recorder, s.Updater = recorder.New("ffmpeg", func() (string, string) { return "", t.TempDir() }, filepath.Join(t.TempDir(), "state"), logging.Discard().Logger),
		updater.New(updater.Options{Current: "dev", Log: logging.Discard().Logger, Enabled: func() bool { return false }})
	if lb, err := s.TunnelOrigin(context.Background()); err != nil || !lb {
		t.Errorf("TunnelOrigin = %v, %v; want loopback", lb, err)
	}
}
