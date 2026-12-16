package surface

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// urlImages imports by url only; an address containing "missing" fails.
type urlImages struct{ urls, paths []string }

func (f *urlImages) ImportPath(_ context.Context, path string) (*ImageRef, error) {
	f.paths = append(f.paths, path)
	return &ImageRef{ID: "0123456789abcdef0123456789abcdef", MediaType: "image/png"}, nil
}

func (f *urlImages) ImportURL(_ context.Context, url string) (*ImageRef, error) {
	f.urls = append(f.urls, url)
	if strings.Contains(url, "missing") {
		return nil, errors.New("the image address answered 404")
	}
	return &ImageRef{ID: "fedcba9876543210fedcba9876543210", MediaType: "image/jpeg", Width: 300, Height: 300}, nil
}

func (f *urlImages) Lookup(string) (*ImageRef, bool) { return nil, false }

func TestResolvePluginImages(t *testing.T) {
	imgs := &urlImages{}
	root := decodeNode(t, `{"type":"stack","children":[
	  {"type":"image","id":"cover","url":"https://covers.example.com/a.jpg","alt":"Cover","fit":"cover","w":1,"h":1,"media":"0123456789abcdef0123456789abcdef"},
	  {"type":"panel","children":[
	    {"type":"image","id":"gone","url":"https://covers.example.com/missing.jpg","alt":"Paper Lanterns","span":2,"height":64},
	    {"type":"image","url":"https://covers.example.com/missing-too.jpg"},
	    {"type":"image","path":"notes/private.png","alt":"A file"},
	    {"type":"image","media":"0123456789abcdef0123456789abcdef","media_type":"image/png"},
	    {"type":"text","value":"Paper Lanterns"}]},
	  {"type":"html","value":"two pictures","images":[
	    {"name":"ok","url":"https://covers.example.com/b.jpg"},
	    {"name":"bad","url":"https://covers.example.com/missing.jpg"},
	    {"name":"file","path":"notes/private.png"},
	    {"name":"ok","url":"https://covers.example.com/c.jpg"}]}
	]}`)
	out, errs := ResolvePluginImages(context.Background(), imgs, root)
	if len(errs) != 7 {
		t.Fatalf("%d pictures were left out: %v", len(errs), errs)
	}
	if len(imgs.paths) != 0 {
		t.Fatalf("a plugin's path was imported: %v", imgs.paths)
	}
	if _, err := Validate(out, DefaultLimits()); err != nil {
		t.Fatalf("the resolved scene does not validate: %v", err)
	}
	raw, _ := json.Marshal(out)
	want := `{"children":[` +
		`{"alt":"Cover","fit":"cover","h":300,"id":"cover","media":"fedcba9876543210fedcba9876543210","media_type":"image/jpeg","type":"image","url":"https://covers.example.com/a.jpg","w":300},` +
		`{"children":[` +
		`{"id":"gone","span":2,"style":"caption","type":"text","value":"Paper Lanterns"},` +
		`{"style":"caption","type":"text","value":"A file"},` +
		`{"type":"text","value":"Paper Lanterns"}],"type":"panel"},` +
		`{"images":[{"h":300,"media":"fedcba9876543210fedcba9876543210","media_type":"image/jpeg","name":"ok","url":"https://covers.example.com/b.jpg","w":300}],` +
		`"type":"html","value":"two pictures"}],"type":"stack"}`
	if string(raw) != want {
		t.Errorf("resolved scene =\n%s\nwant\n%s", raw, want)
	}

	// A scene that is one picture: its text, or an empty node, never nil.
	alt, errs := ResolvePluginImages(context.Background(), imgs, decodeNode(t, `{"type":"image","url":"https://covers.example.com/missing.jpg","alt":"Cover"}`))
	if len(errs) != 1 || alt["type"] != "text" || alt["value"] != "Cover" {
		t.Errorf("a root picture with alt = %v, %v", alt, errs)
	}
	bare, _ := ResolvePluginImages(context.Background(), imgs, decodeNode(t, `{"type":"image","url":"https://covers.example.com/missing.jpg"}`))
	if bare["type"] != "spacer" {
		t.Errorf("a root picture without alt = %v", bare)
	}
	// No media store: every picture is left out, the rest stays.
	none, errs := ResolvePluginImages(context.Background(), nil, decodeNode(t, `{"type":"stack","children":[
	  {"type":"image","url":"https://covers.example.com/a.jpg"},{"type":"text","value":"x"}]}`))
	if len(errs) != 1 || len(asObjects(none["children"])) != 1 {
		t.Errorf("without a store = %v, %v", none, errs)
	}

	// No more than a scene's worth is fetched.
	var kids []string
	for i := 0; i < maxImagesPerScene+3; i++ {
		kids = append(kids, fmt.Sprintf(`{"type":"image","url":"https://covers.example.com/%d.jpg"}`, i))
	}
	many := &urlImages{}
	out, errs = ResolvePluginImages(context.Background(), many, decodeNode(t, `{"type":"stack","children":[`+strings.Join(kids, ",")+`]}`))
	if len(many.urls) != maxImagesPerScene || len(errs) != 3 || len(asObjects(out["children"])) != maxImagesPerScene {
		t.Errorf("%d fetched, %d left out, %d kept", len(many.urls), len(errs), len(asObjects(out["children"])))
	}
}
