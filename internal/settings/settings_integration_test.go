package settings_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"pourops/internal/event"
	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/testutil"
	"pourops/migrations"
)

func TestSettingsStorePersistenceAndValidation(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()

	store := settings.NewSettingsStore(pool, "PourOps")
	if err := store.Refresh(ctx); err != nil {
		t.Fatalf("initial Refresh: %v", err)
	}
	if cfg := store.Pricing(); cfg.SellablePct != 80 || cfg.MarginPct != 50 {
		t.Fatalf("default pricing = %+v", cfg)
	}

	if _, err := store.SaveGeneral(ctx, "PourOps", 40, 50); err == nil {
		t.Fatal("should reject sellable < 50")
	}
	if _, err := store.SaveWebhook(ctx, "http://169.254.169.254/latest/meta-data", "", false, nil); err == nil {
		t.Fatal("should block metadata SSRF URL")
	}

	savedGen, err := store.SaveGeneral(ctx, "北岸精酿", 85, 55)
	if err != nil {
		t.Fatalf("SaveGeneral valid settings: %v", err)
	}
	if savedGen.Brand != "北岸精酿" || savedGen.DefaultSellablePct != 85 || savedGen.DefaultMarginPct != 55 {
		t.Fatalf("savedGen = %+v", savedGen)
	}
	saved, err := store.SaveWebhook(ctx, "https://example.com/hook", "my-secret", false,
		[]string{string(event.EventOrderPaid), string(event.EventKegFinished)},
	)
	if err != nil {
		t.Fatalf("SaveWebhook valid settings: %v", err)
	}
	if saved.Brand != "北岸精酿" || saved.DefaultSellablePct != 85 || saved.DefaultMarginPct != 55 {
		t.Fatalf("saved = %+v", saved)
	}

	// 另起实例从数据库加载，验证持久化生效
	reloaded := settings.NewSettingsStore(pool, "PourOps")
	if err := reloaded.Refresh(ctx); err != nil {
		t.Fatalf("reloaded Refresh: %v", err)
	}
	got := reloaded.Get()
	if got.Brand != "北岸精酿" || got.DefaultSellablePct != 85 || got.DefaultMarginPct != 55 ||
		got.WebhookURL != "https://example.com/hook" || len(got.WebhookEvents) != 2 {
		t.Fatalf("reloaded = %+v", got)
	}

	// 验证酒款分类增删持久化与重加载一致
	if _, err := reloaded.AddBeerCategory(ctx, "赛松"); err != nil {
		t.Fatalf("AddBeerCategory(赛松): %v", err)
	}
	if _, err := reloaded.DeleteBeerCategory(ctx, "皮尔森"); err != nil {
		t.Fatalf("DeleteBeerCategory(皮尔森): %v", err)
	}
	reloaded2 := settings.NewSettingsStore(pool, "PourOps")
	if err := reloaded2.Refresh(ctx); err != nil {
		t.Fatalf("reloaded2 Refresh: %v", err)
	}
	cats := reloaded2.BeerCategories()
	var hasSaison, hasPilsner bool
	for _, c := range cats {
		if c == "赛松" {
			hasSaison = true
		}
		if c == "皮尔森" {
			hasPilsner = true
		}
	}
	if !hasSaison || hasPilsner {
		t.Fatalf("persisted BeerCategories mismatch: %v", cats)
	}
	if _, err := reloaded2.ResetBeerCategories(ctx); err != nil {
		t.Fatalf("ResetBeerCategories: %v", err)
	}
	if len(reloaded2.BeerCategories()) != len(platform.DefaultBeerCategories) {
		t.Fatalf("ResetBeerCategories got %v", reloaded2.BeerCategories())
	}

	// 验证分模块保存（SaveGeneral / SaveWebhook）在数据库持久化层互不覆盖
	if _, err := reloaded2.SaveGeneral(ctx, "南岸酒馆", 88, 60); err != nil {
		t.Fatalf("SaveGeneral: %v", err)
	}
	if _, err := reloaded2.SaveWebhook(ctx, "https://example.com/v3", "sec-v3", false, []string{string(event.EventBeerTapped)}); err != nil {
		t.Fatalf("SaveWebhook: %v", err)
	}
	reloaded3 := settings.NewSettingsStore(pool, "PourOps")
	if err := reloaded3.Refresh(ctx); err != nil {
		t.Fatalf("reloaded3 Refresh: %v", err)
	}
	got3 := reloaded3.Get()
	if got3.Brand != "南岸酒馆" || got3.DefaultSellablePct != 88 || got3.DefaultMarginPct != 60 ||
		got3.BarCount != 3 || got3.TableCount != 4 ||
		got3.WebhookURL != "https://example.com/v3" || got3.WebhookSecret != "sec-v3" ||
		len(got3.WebhookEvents) != 1 || got3.WebhookEvents[0] != string(event.EventBeerTapped) {
		t.Fatalf("isolated module persistence mismatch: %+v", got3)
	}

	// 验证固定台位数量持久化、调小清理空单、以及有未结账单时拒绝调小
	if _, err := reloaded3.SaveSpots(ctx, 5, 6); err != nil {
		t.Fatalf("SaveSpots(5, 6): %v", err)
	}
	reloaded4 := settings.NewSettingsStore(pool, "PourOps")
	if err := reloaded4.Refresh(ctx); err != nil {
		t.Fatalf("reloaded4 Refresh: %v", err)
	}
	if got4 := reloaded4.Get(); got4.BarCount != 5 || got4.TableCount != 6 || got4.Brand != "南岸酒馆" {
		t.Fatalf("SaveSpots reload mismatch: %+v", got4)
	}

	var emptyBar5 int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('bar-5') returning id`).Scan(&emptyBar5); err != nil {
		t.Fatal(err)
	}
	var busyTable6 int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('table-6') returning id`).Scan(&busyTable6); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into order_items (order_id, kind, ref_id, name, unit_cents, ml, qty) values ($1, 'retail', 1, '薯片', 1500, 0, 1)`, busyTable6); err != nil {
		t.Fatal(err)
	}

	// table-6 有未结商品，调小到 4 必须被拦截且不改 bar_count/table_count
	if _, err := reloaded4.SaveSpots(ctx, 3, 4); err == nil {
		t.Fatal("should block shrinking table_count below busy table-6")
	}
	if _, err := reloaded4.SaveSpots(ctx, 3, 6); err != nil {
		t.Fatalf("shrinking bar_count with only empty bar-5 should succeed: %v", err)
	}
	var bar5Cnt int
	if err := pool.QueryRow(ctx, `select count(*)::int from orders where id=$1`, emptyBar5).Scan(&bar5Cnt); err != nil || bar5Cnt != 0 {
		t.Fatalf("empty bar-5 order should be deleted on shrink, cnt=%d err=%v", bar5Cnt, err)
	}
}

func TestSettingsAuditLogAndSpotsShrinkRules(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")
	store := settings.NewSettingsStore(pool, "PourOps")
	if err := store.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// 1. 全部设置写操作均写入 OpSettingsUpdate 审计日志，且 Webhook 日志不泄露密钥或 query token
	if _, err := store.SaveGeneral(ctx, "审计酒馆", 82, 52); err != nil {
		t.Fatalf("SaveGeneral: %v", err)
	}
	if _, err := store.SaveWebhook(ctx, "https://example.com/hook?token=topsecret999", "hmac-secret-xyz", false, []string{string(event.EventOrderPaid)}); err != nil {
		t.Fatalf("SaveWebhook: %v", err)
	}
	if _, err := store.SaveLoyalty(ctx, settings.DefaultLoyaltyConfig()); err != nil {
		t.Fatalf("SaveLoyalty: %v", err)
	}
	if _, err := store.AddBeerCategory(ctx, "科隆"); err != nil {
		t.Fatalf("AddBeerCategory: %v", err)
	}
	if _, err := store.DeleteBeerCategory(ctx, "科隆"); err != nil {
		t.Fatalf("DeleteBeerCategory: %v", err)
	}
	if _, err := store.ResetBeerCategories(ctx); err != nil {
		t.Fatalf("ResetBeerCategories: %v", err)
	}
	if _, err := store.SaveSpots(ctx, 5, 5); err != nil {
		t.Fatalf("SaveSpots(5,5): %v", err)
	}

	var auditCnt int
	if err := pool.QueryRow(ctx, `select count(*)::int from operation_events where kind=$1 and actor='boss'`, platform.OpSettingsUpdate).Scan(&auditCnt); err != nil {
		t.Fatalf("count audit events: %v", err)
	}
	if auditCnt != 7 {
		t.Fatalf("expected 7 settings audit events, got %d", auditCnt)
	}
	var leaked int
	if err := pool.QueryRow(ctx, `select count(*)::int from operation_events where detail like '%topsecret999%' or detail like '%hmac-secret-xyz%'`).Scan(&leaked); err != nil {
		t.Fatalf("check webhook audit leak: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("operation_events leaked webhook secret or URL token: %d rows", leaked)
	}

	// 2. 活跃未过期畅饮阻断缩容；已过期且无未付项畅饮自动关单不硬删；绑会员空单阻断不硬删
	var memberID int64
	if err := pool.QueryRow(ctx, `insert into members (name, phone) values ('测试会员', '13900001111') returning id`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	var memberOrderID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot, member_id) values ('bar-5', $1) returning id`, memberID).Scan(&memberOrderID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSpots(ctx, 4, 5); err == nil || !strings.Contains(err.Error(), "已绑定会员") {
		t.Fatalf("member-bound empty order should block shrink, got err=%v", err)
	}
	var stillThere int
	if err := pool.QueryRow(ctx, `select count(*)::int from orders where id=$1 and closed_at is null`, memberOrderID).Scan(&stillThere); err != nil || stillThere != 1 {
		t.Fatalf("member-bound order must not be deleted, cnt=%d err=%v", stillThere, err)
	}
	if _, err := pool.Exec(ctx, `update orders set member_id=null where id=$1`, memberOrderID); err != nil {
		t.Fatal(err)
	}

	// 活跃畅饮阻断
	var ffOrderID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('table-5') returning id`).Scan(&ffOrderID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := pool.Exec(ctx, `insert into order_free_flows (order_id, rule_name, unit_price_cents, headcount, total_paid_cents, status, started_at, expires_at)
		values ($1, '精酿畅饮', 12800, 1, 12800, 'active', $2, $3)`, ffOrderID, now, now.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSpots(ctx, 4, 4); err == nil || !strings.Contains(err.Error(), "畅饮") {
		t.Fatalf("active free-flow should block shrink, got err=%v", err)
	}

	// 将该畅饮置为已过期（无未付项）后缩容应自动关单且保留历史
	if _, err := pool.Exec(ctx, `update order_free_flows set started_at=$2, expires_at=$3 where order_id=$1`, ffOrderID, now.Add(-25*time.Hour), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSpots(ctx, 4, 4); err != nil {
		t.Fatalf("expired free-flow with 0 unpaid items should auto-close on shrink: %v", err)
	}
	var ffStatus string
	var orderClosed bool
	if err := pool.QueryRow(ctx, `select status from order_free_flows where order_id=$1`, ffOrderID).Scan(&ffStatus); err != nil || ffStatus != "ended" {
		t.Fatalf("expired free-flow status = %q err=%v, want ended", ffStatus, err)
	}
	if err := pool.QueryRow(ctx, `select closed_at is not null from orders where id=$1`, ffOrderID).Scan(&orderClosed); err != nil || !orderClosed {
		t.Fatalf("expired free-flow order must be closed (not deleted), closed=%v err=%v", orderClosed, err)
	}

	// 3. 注入自定义 SpotsShrinkChecker 回调时走注入实现
	var checkerCalled bool
	var gotBar, gotTable int
	store.SetSpotsShrinkChecker(func(_ context.Context, _ pgx.Tx, maxBar, maxTable int) error {
		checkerCalled = true
		gotBar, gotTable = maxBar, maxTable
		return platform.UserErr("自定义缩容校验拦截")
	})
	if _, err := store.SaveSpots(ctx, 2, 3); err == nil || !strings.Contains(err.Error(), "自定义缩容校验拦截") {
		t.Fatalf("injected SpotsShrinkChecker should be called, got err=%v", err)
	}
	if !checkerCalled || gotBar != 2 || gotTable != 3 {
		t.Fatalf("checkerCalled=%v bar=%d table=%d", checkerCalled, gotBar, gotTable)
	}
}
