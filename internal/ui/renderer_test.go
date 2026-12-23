package ui

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"pourops/internal/platform"
)

func TestRendererLayoutAndAssetHelper(t *testing.T) {
	staticFS := fstest.MapFS{
		"js/beer-lookup.js": {Data: []byte("alert(1)")},
	}
	assets, err := NewAssetManifest(staticFS)
	if err != nil {
		t.Fatal(err)
	}

	tmplFS := fstest.MapFS{
		AdminLayoutFile:             {Data: []byte(`{{define "layout"}}<title>{{.Title}}-{{.Brand}}</title><script src="{{asset "/static/js/beer-lookup.js"}}"></script>{{template "content" .}}{{end}}`)},
		"templates/admin/page.html": {Data: []byte(`{{define "content"}}user={{if .Me}}{{.Me.Username}}({{.Me.RoleName}}){{end}}|items={{.ItemsCount}}{{end}}`)},
	}

	r, err := NewRenderer(tmplFS, assets, func() string { return "北岸精酿" }, "admin/page.html")
	if err != nil {
		t.Fatalf("NewRenderer: %v", err)
	}
	r.SetCurrentUserFn(func(*http.Request) *UserView {
		return &UserView{ID: 1, Username: "boss", Role: RoleBoss, Active: true}
	})

	type pageModel struct {
		Layout
		ItemsCount int
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Render(rec, req, "admin/page.html", &pageModel{
		Layout:     Layout{Title: "测试页"},
		ItemsCount: 7,
	})
	body := rec.Body.String()
	if !strings.Contains(body, "<title>测试页-北岸精酿</title>") ||
		!strings.Contains(body, `/static/js/beer-lookup.js?v=`) ||
		!strings.Contains(body, "user=boss(BOSS)|items=7") {
		t.Fatalf("unexpected rendered body: %s", body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("authenticated page Cache-Control = %q, want private, no-store", cc)
	}
}

type failingPage struct {
	Layout
}

func (failingPage) Boom() (string, error) {
	return "", errors.New("boom")
}

func TestRendererBufferedErrorReturnsClean500(t *testing.T) {
	tmplFS := fstest.MapFS{
		AdminLayoutFile:             {Data: []byte(`{{define "layout"}}PREFIX_SHOULD_NOT_LEAK{{template "content" .}}{{end}}`)},
		"templates/admin/fail.html": {Data: []byte(`{{define "content"}}{{.Boom}}{{end}}`)},
	}
	r, err := NewRenderer(tmplFS, nil, func() string { return "PourOps" }, "admin/fail.html")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	r.Render(rec, httptest.NewRequest(http.MethodGet, "/admin/fail", nil), "admin/fail.html", &failingPage{})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "PREFIX_SHOULD_NOT_LEAK") {
		t.Fatalf("buffered render leaked partial HTML on error: %q", rec.Body.String())
	}
}

func TestRendererCacheControlAndScreenIsolation(t *testing.T) {
	tmplFS := fstest.MapFS{
		AdminLayoutFile:                {Data: []byte(`{{define "layout"}}{{template "content" .}}{{end}}`)},
		"templates/admin/page.html":    {Data: []byte(`{{define "content"}}ok{{end}}`)},
		"templates/screen/screen.html": {Data: []byte(`{{define "screen"}}SCREEN:{{.Brand}}|{{.Msg}}|{{if .Me}}ME{{end}}{{end}}`)},
	}
	r, err := NewRenderer(tmplFS, nil, func() string { return "北岸精酿" }, "admin/page.html", ScreenPageFile)
	if err != nil {
		t.Fatal(err)
	}
	var currentUserCalls int
	r.SetCurrentUserFn(func(*http.Request) *UserView {
		currentUserCalls++
		return &UserView{ID: 1, Username: "boss", Role: RoleBoss, Active: true}
	})

	// 1. 认证页显式设置了 Cache-Control: no-store 时不被覆写
	recExplicit := httptest.NewRecorder()
	recExplicit.Header().Set("Cache-Control", "no-store")
	r.Render(recExplicit, httptest.NewRequest(http.MethodGet, "/admin/page", nil), "admin/page.html", &Layout{})
	if cc := recExplicit.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("explicit Cache-Control overwritten: got %q, want no-store", cc)
	}

	// 2. 未登录页不下发 private, no-store
	rAnon, err := NewRenderer(tmplFS, nil, func() string { return "北岸精酿" }, "admin/page.html")
	if err != nil {
		t.Fatal(err)
	}
	recAnon := httptest.NewRecorder()
	rAnon.Render(recAnon, httptest.NewRequest(http.MethodGet, "/admin/login", nil), "admin/page.html", &Layout{})
	if cc := recAnon.Header().Get("Cache-Control"); cc != "" {
		t.Fatalf("unauthenticated page unexpected Cache-Control = %q", cc)
	}

	// 3. 电视大屏跳过 PopFlash 与 currentUser 查库，绝不吞掉后台 Flash
	beforeCalls := currentUserCalls
	postRec := httptest.NewRecorder()
	platform.RedirectMsg(postRec, httptest.NewRequest(http.MethodPost, "/admin/beers", nil), "/admin/beers", "后台提示")
	screenReq := httptest.NewRequest(http.MethodGet, "/screen/", nil)
	for _, c := range postRec.Result().Cookies() {
		screenReq.AddCookie(c)
	}
	screenRec := httptest.NewRecorder()
	r.RenderShell(screenRec, screenReq, ScreenPageFile, "screen", &Layout{})
	if screenRec.Code != http.StatusOK || screenRec.Body.String() != "SCREEN:北岸精酿||" {
		t.Fatalf("screen render = %d body=%q", screenRec.Code, screenRec.Body.String())
	}
	if currentUserCalls != beforeCalls {
		t.Fatalf("screen render must not invoke currentUser lookup (calls %d -> %d)", beforeCalls, currentUserCalls)
	}
	for _, c := range screenRec.Result().Cookies() {
		if c.Name == platform.FlashCookieName {
			t.Fatalf("screen render must not pop/clear %s cookie", platform.FlashCookieName)
		}
	}
}

func TestDefaultPageFilesIncludesCatalogAndExactCount(t *testing.T) {
	const wantCount = 25
	if len(DefaultPageFiles) != wantCount {
		t.Fatalf("len(DefaultPageFiles) = %d, want %d", len(DefaultPageFiles), wantCount)
	}
	seen := make(map[string]bool, len(DefaultPageFiles))
	hasCatalog := false
	for _, f := range DefaultPageFiles {
		if seen[f] {
			t.Fatalf("duplicate page file in DefaultPageFiles: %s", f)
		}
		seen[f] = true
		if f == "admin/catalog.html" {
			hasCatalog = true
		}
	}
	if !hasCatalog {
		t.Fatalf("DefaultPageFiles missing admin/catalog.html")
	}
}
