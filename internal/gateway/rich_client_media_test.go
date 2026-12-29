package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/media"
	"conduit/internal/principal"
)

func mediaTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const testSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 10"><rect width="20" height="10"/></svg>`

// newMediaGateway returns a gateway with a media store and a workspace,
// both in temp directories.
func newMediaGateway(t *testing.T) (*Gateway, string) {
	t.Helper()
	workspace := t.TempDir()
	store, err := media.NewStore(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Workspace.ContextDir = workspace
	cfg.Tools.Sandbox.WorkspaceDir = workspace
	cfg.Tools.Sandbox.AllowedPaths = []string{workspace}
	return &Gateway{config: cfg, logger: slog.New(slog.DiscardHandler), media: store}, workspace
}

func mediaServer(t *testing.T, g *Gateway) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	h := limitRequestBody(http.HandlerFunc(g.handleMedia), media.DefaultMaxBytes)
	mux.Handle("/api/media", h)
	mux.Handle("/api/media/", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func upload(t *testing.T, srv *httptest.Server, data []byte, name string) (int, map[string]interface{}) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/media", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Filename", name)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestMediaUploadAndFetch(t *testing.T) {
	g, workspace := newMediaGateway(t)
	srv := mediaServer(t, g)
	data := mediaTestPNG(t, 12, 8)

	status, out := upload(t, srv, data, "chart.png")
	if status != http.StatusOK {
		t.Fatalf("upload status %d: %v", status, out)
	}
	id, _ := out["id"].(string)
	rel, _ := out["path"].(string)
	if !media.ValidID(id) || out["media_type"] != "image/png" || out["width"] != float64(12) || out["height"] != float64(8) {
		t.Fatalf("upload answer = %v", out)
	}
	// The upload is also a file the agent's tools can open.
	if !strings.HasPrefix(rel, "uploads/") || !strings.HasSuffix(rel, ".png") {
		t.Fatalf("workspace path = %q", rel)
	}
	if saved, err := os.ReadFile(filepath.Join(workspace, filepath.FromSlash(rel))); err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("workspace copy: %v", err)
	}

	resp, err := srv.Client().Get(srv.URL + "/api/media/" + id)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("fetch status %d, %d bytes", resp.StatusCode, len(body))
	}
	if resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("fetch headers = %v", resp.Header)
	}

	// An SVG is served as an image with scripts and network shut off.
	_, svg := upload(t, srv, []byte(testSVG), "logo.svg")
	resp, _ = srv.Client().Get(srv.URL + "/api/media/" + svg["id"].(string))
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "image/svg+xml" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("svg headers = %v", resp.Header)
	}

	// What is refused.
	if status, _ := upload(t, srv, []byte("<html><script>x</script></html>"), "page.png"); status != http.StatusUnsupportedMediaType {
		t.Errorf("html upload status %d", status)
	}
	if status, _ := upload(t, srv, nil, "empty.png"); status != http.StatusBadRequest {
		t.Errorf("empty upload status %d", status)
	}
	for _, path := range []string{"/api/media/0123456789abcdef0123456789abcdef", "/api/media/..%2f..%2fetc%2fpasswd", "/api/media/short"} {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
	// Without a store the endpoints say so.
	g.media = nil
	if status, _ := upload(t, srv, data, "chart.png"); status != http.StatusServiceUnavailable {
		t.Errorf("upload without a store = %d", status)
	}
}

func TestChatAttachments(t *testing.T) {
	g, _ := newMediaGateway(t)
	srv := mediaServer(t, g)
	_, pic := upload(t, srv, mediaTestPNG(t, 4, 4), "photo.png")
	_, svg := upload(t, srv, []byte(testSVG), "diagram.svg")
	picID, svgID := pic["id"].(string), svg["id"].(string)

	atts, forAI, stored, err := g.chatAttachments(principal.Owner, []string{picID, svgID}, "what is this?")
	if err != nil {
		t.Fatal(err)
	}
	// The PNG goes to the model; the SVG is a file for its tools.
	if len(atts) != 1 || atts[0].Type != "image" || atts[0].MediaType != "image/png" || len(atts[0].Data) == 0 {
		t.Fatalf("attachments = %+v", atts)
	}
	if !strings.HasPrefix(forAI, "what is this?\n\n[Attached image: photo.png, image/png, saved at uploads/") ||
		!strings.Contains(forAI, "diagram.svg, image/svg+xml") || !strings.Contains(forAI, "open the file with your tools") {
		t.Fatalf("text for the model = %q", forAI)
	}
	if !strings.HasPrefix(stored, "[Photo] what is this?\n[Attached image: photo.png") {
		t.Fatalf("stored text = %q", stored)
	}
	// No words, only a picture.
	_, forAI, stored, err = g.chatAttachments(principal.Owner, []string{picID}, "")
	if err != nil || !strings.HasPrefix(forAI, "[Attached image: photo.png") || !strings.HasPrefix(stored, "[Sent a photo]") {
		t.Fatalf("picture only: %q / %q / %v", forAI, stored, err)
	}

	// A picture the agent showed cannot be replayed as the user's.
	shown, err := g.media.Put(mediaTestPNG(t, 5, 5), "shown.png", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := g.chatAttachments(principal.Owner, []string{shown.ID}, "x"); err == nil {
		t.Error("an image that was not uploaded was accepted as an attachment")
	}
	if _, _, _, err := g.chatAttachments(principal.Owner, []string{"0123456789abcdef0123456789abcdef"}, "x"); err == nil {
		t.Error("an unknown id was accepted")
	}
	many := make([]string, maxChatAttachments+1)
	for i := range many {
		many[i] = picID
	}
	if _, _, _, err := g.chatAttachments(principal.Owner, many, "x"); err == nil {
		t.Error("too many attachments were accepted")
	}
}

func TestImageImporter(t *testing.T) {
	g, workspace := newMediaGateway(t)
	importer := mediaImporter{g: g}
	ctx := context.Background()

	if err := os.MkdirAll(filepath.Join(workspace, "charts"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(workspace, "charts", "latency.png"), mediaTestPNG(t, 30, 20), 0o600)
	_ = os.WriteFile(filepath.Join(workspace, "notes.txt"), []byte("not a picture"), 0o600)

	ref, err := importer.ImportPath(ctx, "charts/latency.png")
	if err != nil || ref.MediaType != "image/png" || ref.Width != 30 || ref.Height != 20 {
		t.Fatalf("import path = %+v, %v", ref, err)
	}
	if known, ok := importer.Lookup(ref.ID); !ok || known.Width != 30 {
		t.Fatalf("lookup = %+v, %v", known, ok)
	}
	// A picture the agent showed is not an upload.
	if item, _ := g.media.Stat(ref.ID); item == nil || item.Upload {
		t.Fatalf("imported item = %+v", item)
	}

	// Outside the sandbox, missing, a directory, not an image.
	outside := filepath.Join(t.TempDir(), "secret.png")
	_ = os.WriteFile(outside, mediaTestPNG(t, 2, 2), 0o600)
	for name, path := range map[string]string{
		"outside the sandbox": outside,
		"parent traversal":    "../" + filepath.Base(filepath.Dir(outside)) + "/secret.png",
		"missing":             "charts/none.png",
		"a directory":         "charts",
		"not an image":        "notes.txt",
	} {
		if _, err := importer.ImportPath(ctx, path); err == nil {
			t.Errorf("%s: import succeeded", name)
		}
	}

	// By address. The test server is on loopback, which the real client
	// refuses, so the test supplies its own.
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/logo.svg":
			_, _ = w.Write([]byte(testSVG))
		case "/page":
			_, _ = w.Write([]byte("<html>hello</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer web.Close()
	if _, err := importer.ImportURL(ctx, web.URL+"/logo.svg"); err == nil {
		t.Error("a loopback address was fetched by the guarded client")
	}
	g.mediaHTTPClient = web.Client()
	ref, err = importer.ImportURL(ctx, web.URL+"/logo.svg")
	if err != nil || ref.MediaType != "image/svg+xml" || ref.Width != 20 || ref.Height != 10 {
		t.Fatalf("import url = %+v, %v", ref, err)
	}
	for name, u := range map[string]string{"not an image": web.URL + "/page", "404": web.URL + "/gone", "file scheme": "file:///etc/passwd"} {
		if _, err := importer.ImportURL(ctx, u); err == nil {
			t.Errorf("%s: import succeeded", name)
		}
	}
}

func TestPruneMediaKeepsNothingItShouldNot(t *testing.T) {
	g, _ := newMediaGateway(t)
	item, _ := g.media.Put(mediaTestPNG(t, 3, 3), "", false)
	g.pruneMedia() // recent: kept
	if _, err := g.media.Stat(item.ID); err != nil {
		t.Fatalf("a fresh item was pruned: %v", err)
	}
	g.media = nil
	g.pruneMedia() // no store: no panic
}
