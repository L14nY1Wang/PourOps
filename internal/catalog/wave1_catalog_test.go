package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/testutil"
	"pourops/internal/ui"
	"pourops/migrations"
	"pourops/web"
)

func TestCatalogTemplateRendersWithoutInlineHandlers(t *testing.T) {
	renderer := ui.MustRenderer(web.TemplatesFS, nil, func() string { return "PourOps" }, "admin/catalog.html")
	rec := httptest.NewRecorder()
	abv := 6.5
	renderer.Render(rec, nil, "admin/catalog.html", &CatalogPage{
		Layout: ui.Layout{
			Title: "历史酒单",
			Nav:   "catalog",
			Me:    &ui.UserView{ID: 1, Username: "boss", Role: ui.RoleBoss, Active: true},
		},
		TotalCount:  2,
		PosterStats: PosterDirStats{Count: 3, TotalBytes: 2 * 1024 * 1024},
		Items: []CatalogBeer{
			{ID: 1, Brewery: "树屋", Name: "尤利乌斯", Style: "Hazy IPA", Category: "IPA", ABV: &abv, CapacityML: 20000, CostCents: 120000, Price330: 5800},
		},
	})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || len(body) == 0 {
		t.Fatalf("admin/catalog.html render failed: status=%d len=%d", rec.Code, len(body))
	}
	for _, want := range []string{
		`/admin/catalog/cleanup-posters`,
		`/admin/catalog/1/delete`,
		`/admin/settings/catalog/export?format=json`,
		`/admin/settings/catalog/export?format=csv`,
		`/admin/settings/catalog/export?format=zip`,
		`2.00 MB`,
		`尤利乌斯`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin/catalog.html missing %q", want)
		}
	}
	for _, forbidden := range []string{"ZgotmplZ", "onsubmit=", "onclick="} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("admin/catalog.html must not contain %q", forbidden)
		}
	}
}

func TestCatalogExportFormatsAndManagementHandlers(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()
	cfg := settings.NewSettingsStore(pool, "PourOps")
	store, err := NewPosterStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	renderer := ui.MustRenderer(web.TemplatesFS, nil, cfg.Brand, "admin/catalog.html")
	svc := NewService(pool, cfg, nil, store)
	svc.SetRenderer(renderer)

	usedPoster, err := store.SaveBytes(samplePNGBytes())
	if err != nil {
		t.Fatal(err)
	}
	orphanOld, err := store.SaveBytes(sampleJPEGBytes())
	if err != nil {
		t.Fatal(err)
	}
	orphanFresh, err := store.SaveBytes(sampleGIFBytes())
	if err != nil {
		t.Fatal(err)
	}
	// 把 orphanOld 的修改时间回拨至 1 小时前，orphanFresh 保持刚写入以校验宽限期保护。
	oldName, _ := ParsePosterFilename(orphanOld)
	oldTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(store.Dir(), oldName), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	catID, err := SaveCatalogBeer(ctx, pool, CatalogBeer{
		Brewery:    "高岩",
		Name:       "苹果西打",
		Style:      "Dry Cider",
		Category:   "西打",
		PosterURL:  usedPoster,
		CapacityML: 20000,
		CostCents:  90000,
		Price330:   4200,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 支持 format=json / format=csv / format=zip，拒绝未知格式。
	recJSON := httptest.NewRecorder()
	svc.CatalogExport(recJSON, httptest.NewRequest(http.MethodGet, "/admin/settings/catalog/export?format=json", nil))
	if recJSON.Code != http.StatusOK || !strings.Contains(recJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("JSON export failed: code=%d ct=%q", recJSON.Code, recJSON.Header().Get("Content-Type"))
	}
	var doc map[string]any
	if err := json.Unmarshal(recJSON.Body.Bytes(), &doc); err != nil || !strings.Contains(recJSON.Body.String(), "苹果西打") {
		t.Fatalf("JSON export body invalid: err=%v body=%s", err, recJSON.Body.String())
	}

	recCSV := httptest.NewRecorder()
	svc.CatalogExport(recCSV, httptest.NewRequest(http.MethodGet, "/admin/settings/catalog/export?format=csv", nil))
	if recCSV.Code != http.StatusOK || !strings.Contains(recCSV.Header().Get("Content-Type"), "text/csv") || !strings.Contains(recCSV.Body.String(), "苹果西打") {
		t.Fatalf("CSV export failed: code=%d ct=%q", recCSV.Code, recCSV.Header().Get("Content-Type"))
	}

	recBad := httptest.NewRecorder()
	svc.CatalogExport(recBad, httptest.NewRequest(http.MethodGet, "/admin/settings/catalog/export?format=xml", nil))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("unknown export format should return 400, got %d", recBad.Code)
	}

	// 2. 孤儿清理仅删超过宽限期且无引用的文件，保留在用文件与刚上传未满宽限期文件。
	recClean := httptest.NewRecorder()
	svc.CatalogCleanupPosters(recClean, httptest.NewRequest(http.MethodPost, "/admin/catalog/cleanup-posters", nil))
	if recClean.Code != http.StatusSeeOther {
		t.Fatalf("cleanup-posters status = %d", recClean.Code)
	}
	if store.Exists(orphanOld) {
		t.Fatalf("超过宽限期的孤儿酒标 %s 应被清理", orphanOld)
	}
	if !store.Exists(usedPoster) {
		t.Fatalf("被历史酒单引用的酒标 %s 不得被清理", usedPoster)
	}
	if !store.Exists(orphanFresh) {
		t.Fatalf("刚创建未满 5 分钟宽限期的文件 %s 不得被误清", orphanFresh)
	}

	// 3. /admin/catalog 列表与删除历史酒款同步回收其无引用本地酒标。
	recList := httptest.NewRecorder()
	svc.CatalogList(recList, httptest.NewRequest(http.MethodGet, "/admin/catalog?q=西打", nil))
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), "苹果西打") {
		t.Fatalf("CatalogList failed: code=%d", recList.Code)
	}

	reqDel := httptest.NewRequest(http.MethodPost, "/admin/catalog/"+strconv.FormatInt(catID, 10)+"/delete", nil)
	reqDel.SetPathValue("id", strconv.FormatInt(catID, 10))
	recDel := httptest.NewRecorder()
	svc.CatalogDelete(recDel, reqDel)
	if recDel.Code != http.StatusSeeOther || recDel.Header().Get("Location") != "/admin/catalog" {
		t.Fatalf("CatalogDelete status=%d loc=%q", recDel.Code, recDel.Header().Get("Location"))
	}
	if store.Exists(usedPoster) {
		t.Fatalf("删除历史酒款后无引用的旧酒标 %s 应被自动回收", usedPoster)
	}
}

func TestToggleBeerRequiresActiveKegForOnScreen(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()

	beerID, err := SaveBeer(ctx, pool, Beer{
		No: "01", Brewery: "测试厂", Name: "无桶上屏测试", Category: "IPA", OnScreen: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 无活跃在售桶时，不允许直接设为上屏在售。
	if _, err := ToggleBeer(ctx, pool, beerID); err == nil {
		t.Fatal("无活跃在售桶时 ToggleBeer 设为上屏应报错")
	} else if _, isUser := platform.UserErrorMessage(err); !isUser {
		t.Fatalf("应返回 UserErr，实际 %v", err)
	}

	// 2. 接入一桶在售桶后，允许上屏与下屏。
	var kegID int64
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, tapped_at) values ($1, 20000, 100000, now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	on, err := ToggleBeer(ctx, pool, beerID)
	if err != nil || !on {
		t.Fatalf("有活跃在售桶时 ToggleBeer 应成功上屏: on=%v err=%v", on, err)
	}

	// 3. 即使酒桶已结桶，仍允许将异常在屏酒款下屏（on_screen=false）。
	if _, err := pool.Exec(ctx, `update kegs set finished_at = now() where id=$1`, kegID); err != nil {
		t.Fatal(err)
	}
	on, err = ToggleBeer(ctx, pool, beerID)
	if err != nil || on {
		t.Fatalf("结桶后仍应允许 ToggleBeer 下屏: on=%v err=%v", on, err)
	}

	// 4. ListScreenBeers 下推过滤空编号酒款。
	if _, err := SaveBeer(ctx, pool, Beer{No: "", Brewery: "测试厂", Name: "未编号酒款", Category: "IPA"}); err != nil {
		t.Fatal(err)
	}
	screenBeers, err := ListScreenBeers(ctx, pool)
	if err != nil || len(screenBeers) != 1 || screenBeers[0].ID != beerID {
		t.Fatalf("ListScreenBeers 应仅返回有编号酒款，实际 len=%d err=%v", len(screenBeers), err)
	}
}

func TestLocalizeAllPostersTriggersOnChangedCallback(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()
	store, err := NewPosterStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.SetHTTPClientForTest(mockPosterClient(samplePNGBytes()), false)

	var storeCb, argCb atomic.Int32
	store.SetOnLocalized(func() { storeCb.Add(1) })

	// 无远程酒标时不应误触回调。
	if n := LocalizeAllPosters(ctx, pool, store, func() { argCb.Add(1) }); n != 0 {
		t.Fatalf("no remote posters: n=%d", n)
	}
	if storeCb.Load() != 0 || argCb.Load() != 0 {
		t.Fatalf("0 张本地化不应触发回调: store=%d arg=%d", storeCb.Load(), argCb.Load())
	}

	// 存在远程酒标且本地化成功时触发回调。
	if _, err := SaveBeer(ctx, pool, Beer{
		No: "02", Brewery: "远端厂", Name: "远端酒标款", Category: "IPA", PosterURL: "https://cdn.example/notify.png",
	}); err != nil {
		t.Fatal(err)
	}
	if n := LocalizeAllPosters(ctx, pool, store, func() { argCb.Add(1) }); n != 1 {
		t.Fatalf("LocalizeAllPosters = %d, want 1", n)
	}
	if storeCb.Load() != 1 || argCb.Load() != 1 {
		t.Fatalf("本地化成功后应触发回调: store=%d arg=%d", storeCb.Load(), argCb.Load())
	}
}
