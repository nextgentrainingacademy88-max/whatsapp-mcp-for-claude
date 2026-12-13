package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setGuardGlobals points the package settings at a test bridge for one test.
func setGuardGlobals(t *testing.T, token string) {
	t.Helper()
	oldToken, oldPort, oldHost := bridgeToken, bridgePort, bridgeHost
	bridgeToken, bridgePort, bridgeHost = token, 8080, "127.0.0.1"
	t.Cleanup(func() { bridgeToken, bridgePort, bridgeHost = oldToken, oldPort, oldHost })
}

// guardedStatus sends one request through requireToken and returns the status code.
func guardedStatus(t *testing.T, method, host string, headers map[string]string, body string) (int, bool) {
	t.Helper()
	reached := false
	h := requireToken(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(method, "/api/send", strings.NewReader(body))
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec.Code, reached
}

func goodHeaders() map[string]string {
	return map[string]string{"X-Bridge-Token": "secret-token", "Content-Type": "application/json"}
}

func TestGuardAcceptsCorrectRequest(t *testing.T) {
	setGuardGlobals(t, "secret-token")
	for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080", "LOCALHOST:8080"} {
		code, reached := guardedStatus(t, http.MethodPost, host, goodHeaders(), `{"recipient":"15551234567","message":"hi"}`)
		if code != http.StatusOK || !reached {
			t.Errorf("host %s: want 200 and handler reached, got %d reached=%v", host, code, reached)
		}
	}
	// JSON with a charset is still JSON
	h := goodHeaders()
	h["Content-Type"] = "application/json; charset=utf-8"
	if code, _ := guardedStatus(t, http.MethodPost, "127.0.0.1:8080", h, "{}"); code != http.StatusOK {
		t.Errorf("json with charset: want 200, got %d", code)
	}
	// a GET (health) needs no Content-Type
	g := map[string]string{"X-Bridge-Token": "secret-token"}
	if code, _ := guardedStatus(t, http.MethodGet, "127.0.0.1:8080", g, ""); code != http.StatusOK {
		t.Errorf("GET without content type: want 200, got %d", code)
	}
}

func TestGuardRejectsOrigin(t *testing.T) {
	setGuardGlobals(t, "secret-token")
	h := goodHeaders()
	h["Origin"] = "http://evil.example"
	code, reached := guardedStatus(t, http.MethodPost, "127.0.0.1:8080", h, "{}")
	if code != http.StatusForbidden || reached {
		t.Errorf("Origin header: want 403, got %d reached=%v", code, reached)
	}
	h = goodHeaders()
	h["Sec-Fetch-Site"] = "cross-site"
	if code, _ := guardedStatus(t, http.MethodPost, "127.0.0.1:8080", h, "{}"); code != http.StatusForbidden {
		t.Errorf("Sec-Fetch-Site header: want 403, got %d", code)
	}
}

func TestGuardRejectsWrongContentType(t *testing.T) {
	setGuardGlobals(t, "secret-token")
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data", ""} {
		h := goodHeaders()
		if ct == "" {
			delete(h, "Content-Type")
		} else {
			h["Content-Type"] = ct
		}
		code, reached := guardedStatus(t, http.MethodPost, "127.0.0.1:8080", h, `{"recipient":"1"}`)
		if code != http.StatusUnsupportedMediaType || reached {
			t.Errorf("content type %q: want 415, got %d reached=%v", ct, code, reached)
		}
	}
}

func TestGuardRejectsBadHost(t *testing.T) {
	setGuardGlobals(t, "secret-token")
	for _, host := range []string{"evil.example", "evil.example:8080", "127.0.0.1", "127.0.0.1:9999", "localhost.evil.example:8080", ""} {
		code, reached := guardedStatus(t, http.MethodPost, host, goodHeaders(), "{}")
		if code != http.StatusForbidden || reached {
			t.Errorf("host %q: want 403, got %d reached=%v", host, code, reached)
		}
	}
}

func TestGuardRejectsMissingOrWrongToken(t *testing.T) {
	setGuardGlobals(t, "secret-token")
	for name, tok := range map[string]string{"missing": "", "wrong": "not-the-token", "prefix": "secret"} {
		h := goodHeaders()
		if tok == "" {
			delete(h, "X-Bridge-Token")
		} else {
			h["X-Bridge-Token"] = tok
		}
		code, reached := guardedStatus(t, http.MethodPost, "127.0.0.1:8080", h, "{}")
		if code != http.StatusUnauthorized || reached {
			t.Errorf("%s token: want 401, got %d reached=%v", name, code, reached)
		}
	}
}

func TestGuardFailsClosedWithoutConfiguredToken(t *testing.T) {
	setGuardGlobals(t, "")
	h := goodHeaders()
	delete(h, "X-Bridge-Token")
	if code, reached := guardedStatus(t, http.MethodPost, "127.0.0.1:8080", h, "{}"); code != http.StatusUnauthorized || reached {
		t.Errorf("no token configured: want 401, got %d reached=%v", code, reached)
	}
}

func TestEnsureBridgeTokenCreatesAndReusesFile(t *testing.T) {
	oldStore, oldToken := storeDir, bridgeToken
	t.Cleanup(func() { storeDir, bridgeToken = oldStore, oldToken })
	storeDir, bridgeToken = filepath.Join(t.TempDir(), "store"), ""

	if err := ensureBridgeToken(); err != nil {
		t.Fatal(err)
	}
	first := bridgeToken
	if len(first) != 64 {
		t.Fatalf("want a 32-byte hex token (64 chars), got %d chars", len(first))
	}
	onDisk, err := os.ReadFile(filepath.Join(storeDir, bridgeTokenFile))
	if err != nil || strings.TrimSpace(string(onDisk)) != first {
		t.Fatalf("token file missing or different: %v", err)
	}
	bridgeToken = ""
	if err := ensureBridgeToken(); err != nil || bridgeToken != first {
		t.Fatalf("second start must reuse the token file, got %q err=%v", bridgeToken, err)
	}
	// an explicit WA_BRIDGE_TOKEN wins and writes nothing
	storeDir, bridgeToken = filepath.Join(t.TempDir(), "other"), "from-env"
	if err := ensureBridgeToken(); err != nil || bridgeToken != "from-env" {
		t.Fatalf("env token must win, got %q err=%v", bridgeToken, err)
	}
	if _, err := os.Stat(filepath.Join(storeDir, bridgeTokenFile)); err == nil {
		t.Error("no token file should be written when WA_BRIDGE_TOKEN is set")
	}
}

// ---- which files may be sent ---------------------------------------------------------------------

func setupStore(t *testing.T) (store, outside string) {
	t.Helper()
	oldStore := storeDir
	t.Cleanup(func() { storeDir = oldStore })
	root := t.TempDir()
	store = filepath.Join(root, "store")
	outside = filepath.Join(root, "documents")
	for _, d := range []string{filepath.Join(store, "media", "chat1"), outside} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	storeDir = store
	return store, outside
}

func write(t *testing.T, path string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidateMediaPathRefusesRelativePath(t *testing.T) {
	_, outside := setupStore(t)
	write(t, filepath.Join(outside, "a.pdf"))
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	os.Chdir(outside)
	for _, p := range []string{"a.pdf", "./a.pdf", "store/whatsapp.db", "../documents/a.pdf"} {
		if _, err := validateMediaPath(p); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("%q: want an 'absolute path' error, got %v", p, err)
		}
	}
}

func TestValidateMediaPathRefusesSessionFiles(t *testing.T) {
	store, outside := setupStore(t)
	for _, p := range []string{
		write(t, filepath.Join(store, "whatsapp.db")),
		write(t, filepath.Join(store, "messages.db")),
		write(t, filepath.Join(store, "messages.db-wal")),
		write(t, filepath.Join(store, "media", "chat1", "copy.db")),
		write(t, filepath.Join(store, bridgeTokenFile)),
		write(t, filepath.Join(outside, "WhatsApp.DB")),
		write(t, filepath.Join(outside, bridgeTokenFile)),
	} {
		if _, err := validateMediaPath(p); err == nil {
			t.Errorf("%s must be refused", p)
		}
	}
}

func TestValidateMediaPathStoreRules(t *testing.T) {
	store, outside := setupStore(t)
	write(t, filepath.Join(store, "notes.txt"))
	if _, err := validateMediaPath(filepath.Join(store, "notes.txt")); err == nil {
		t.Error("a file in the store folder outside media/ must be refused")
	}
	if _, err := validateMediaPath(filepath.Join(store, "media", "..", "notes.txt")); err == nil {
		t.Error("a .. path out of media/ must be refused")
	}
	for _, ok := range []string{
		write(t, filepath.Join(store, "media", "chat1", "id1_photo.jpg")),
		write(t, filepath.Join(outside, "report.pdf")),
	} {
		if _, err := validateMediaPath(ok); err != nil {
			t.Errorf("%s should be allowed: %v", ok, err)
		}
	}
	if _, err := validateMediaPath(filepath.Join(outside, "missing.pdf")); err == nil {
		t.Error("a missing file must be refused")
	}
}

func TestValidateMediaPathOutbox(t *testing.T) {
	_, outside := setupStore(t)
	t.Setenv("WA_OUTBOX_DIR", filepath.Join(outside, "outbox"))
	os.MkdirAll(filepath.Join(outside, "outbox"), 0700)
	if _, err := validateMediaPath(write(t, filepath.Join(outside, "outbox", "ok.pdf"))); err != nil {
		t.Errorf("file in outbox should be allowed: %v", err)
	}
	if _, err := validateMediaPath(write(t, filepath.Join(outside, "other.pdf"))); err == nil {
		t.Error("file outside the outbox must be refused")
	}
}

// ---- downloaded file names -----------------------------------------------------------------------

func TestLocalMediaNameIsUniquePerMessage(t *testing.T) {
	// two photos stored in the same second get the same original name, and two documents can share one
	same := "image_20260101_120000.jpg"
	a, b := localMediaName("3EB0AAAA", same), localMediaName("3EB0BBBB", same)
	if a == b {
		t.Fatalf("different message ids must give different file names, both %q", a)
	}
	if !strings.HasPrefix(a, "3EB0AAAA_") || !strings.HasSuffix(a, same) {
		t.Errorf("unexpected name %q", a)
	}
	if localMediaName("3EB0AAAA", "report.pdf") != localMediaName("3EB0AAAA", "report.pdf") {
		t.Error("the same message must always map to the same file name")
	}
	if localMediaName("id1", "report.pdf") == localMediaName("id2", "report.pdf") {
		t.Error("documents with the same name in different messages must not collide")
	}
}

func TestLocalMediaNameIsSafe(t *testing.T) {
	cases := []string{`..\..\evil.exe`, "../../etc/passwd", `C:\Windows\x.dll`, "a<b>c:d|e?.pdf", "..", ".", "", "con.txt\x00x"}
	for _, in := range cases {
		name := localMediaName("../x/ID", in)
		if strings.ContainsAny(name, `/\:*?"<>|`+"\x00") || strings.Contains(name, "..") {
			t.Errorf("unsafe name %q from %q", name, in)
		}
		if filepath.Base(name) != name {
			t.Errorf("name %q has path parts", name)
		}
	}
	if got := localMediaName("id", strings.Repeat("x", 500)+".pdf"); len([]rune(got)) > 64+1+120 || !strings.HasSuffix(got, ".pdf") {
		t.Errorf("long name not shortened with its extension kept: %d runes", len([]rune(got)))
	}
	if got := safeComponent("120363@g.us", 100); got != "120363@g.us" {
		t.Errorf("a normal chat id must stay readable, got %q", got)
	}
}

func TestPurgeMediaCacheOnlyTouchesMedia(t *testing.T) {
	store, _ := setupStore(t)
	old := time.Now().Add(-100 * 24 * time.Hour)
	oldMedia := write(t, filepath.Join(store, "media", "chat1", "id_old.jpg"))
	newMedia := write(t, filepath.Join(store, "media", "chat1", "id_new.jpg"))
	otherChatDir := filepath.Join(store, "somefolder")
	os.MkdirAll(otherChatDir, 0700)
	stray := write(t, filepath.Join(otherChatDir, "keep_me.txt"))
	session := write(t, filepath.Join(store, "whatsapp.db"))
	for _, p := range []string{oldMedia, stray, session} {
		os.Chtimes(p, old, old)
	}
	purgeMediaCache(mediaDir(), time.Now().Add(-30*24*time.Hour))
	if _, err := os.Stat(oldMedia); err == nil {
		t.Error("an old downloaded file should be removed")
	}
	for _, keep := range []string{newMedia, stray, session} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s must not be deleted: %v", keep, err)
		}
	}
}
