package report

import (
	"context"
	"testing"
	"time"

	"pourops/internal/loyalty"
	"pourops/internal/platform"
	"pourops/internal/pos"
	"pourops/internal/ui"
	"pourops/migrations"
)

func TestLoyaltyReportReconciliationAndOrderRecords(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	keg := seedKeg(t, pool, 5800)
	retail := seedRetail(t, pool, 3000, 1000, 10)
	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "测试会员", "13800001111")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberID, 20000, 2000, "qr", "测试充值", "rc-rep-1"); err != nil {
		t.Fatal(err)
	}
	plans, err := loyalty.ListPassPlans(mgrCtx, pool, true)
	if err != nil || len(plans) == 0 {
		t.Fatal(err)
	}
	if _, err := loyalty.IssuePass(mgrCtx, pool, memberID, plans[0].ID, "cash", "买月卡", "ps-rep-1"); err != nil {
		t.Fatal(err)
	}

	orderID, err := pos.EnsureOrder(mgrCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := pos.BindOrderMember(mgrCtx, pool, orderID, memberID); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddOrderItem(mgrCtx, pool, orderID, "beer", keg, "测试酒厂 · 测试IPA", 5800, 330); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddOrderItem(mgrCtx, pool, orderID, "retail", retail, "薯片 原味", 3000, 0); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, orderID)

	// 月卡免 5800 啤酒 + 85折折让零售 3000 -> 折450 -> 实收 2550
	var rule85 int64
	if err := pool.QueryRow(mgrCtx, `select id from discount_rules where allow_staff=false and kind='percent' limit 1`).Scan(&rule85); err != nil {
		t.Fatal(err)
	}
	res, err := pos.PayItemsWithOptions(mgrCtx, pool, pos.ManualGateway{}, orderID, ids, pos.PayOptions{
		MemberID:       &memberID,
		UsePass:        true,
		DiscountRuleID: &rule85,
		Method:         "balance",
		IdempotencyKey: "pay-rep-1",
	})
	if err != nil {
		t.Fatalf("结账失败: %v", err)
	}
	if res.AmountCents != 2550 || res.PassDiscountCents != 5800 || res.ManualDiscountCents != 450 {
		t.Fatalf("res = %+v", res)
	}

	now := time.Now()
	start := platform.BusinessDayStart(now)
	end := start.AddDate(0, 0, 1)
	tx, err := beginReadOnlyTimeoutTx(mgrCtx, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(mgrCtx)

	sales, err := LoadSalesInsights(mgrCtx, tx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if sales.Current.Revenue != 2550 || sales.Retail.Revenue != 2550 || sales.Draft.Revenue != 0 {
		t.Fatalf("营业额应只统计折后商品净收入 2550（不含充值20000和月卡29900），实际 %+v", sales)
	}
	if len(sales.Top) != 2 || sales.Top[0].Revenue+sales.Top[1].Revenue != 2550 {
		t.Fatalf("商品榜营收合计应与净营业额 2550 严格对账，实际 %+v", sales.Top)
	}

	li, err := LoadLoyaltyInsights(mgrCtx, tx, start, end, now)
	if err != nil {
		t.Fatal(err)
	}
	if li.DiscountTotal != 6250 || li.PassCupsRedeemed != 1 || li.BalanceConsumedCents != 2550 ||
		li.ExternalReceivedCents != 0 || li.RechargeCashCents != 20000 || li.RechargeBonusCents != 2000 ||
		li.PassSalesCashCents != int64(plans[0].PriceCents) || li.TotalCashInflowCents() != 20000+int64(plans[0].PriceCents) {
		t.Fatalf("会员预收与优惠统计不对: %+v", li)
	}
	_ = tx.Rollback(mgrCtx)

	recOrd, checkouts, _, _, err := LoadRecordDetail(mgrCtx, pool, orderID)
	if err != nil {
		t.Fatal(err)
	}
	if recOrd.MemberName != "测试会员" || recOrd.Gross != 8800 || recOrd.Discount != 6250 || recOrd.Total != 2550 ||
		len(checkouts) != 1 || checkouts[0].Payment.BalancePaid != 2550 || checkouts[0].Payment.PassCups != 1 {
		t.Fatalf("订单详情报表记录不对: order=%+v checkouts=%+v", recOrd, checkouts)
	}
}

func TestFreeFlowReportReconciliation(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	var beerID, kegID int64
	if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('1', '测试酒厂', '畅饮拉格', 4500, true) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 20000, now(), now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	retailID := seedRetail(t, pool, 3000, 1000, 10)

	ruleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name:         "百元畅饮测试",
		Kind:         "free_flow",
		FixedCents:   10000,
		AllowedTaps:  "1-3",
		MaxUnitCents: 5000,
		AllowStaff:   true,
		Active:       true,
		SortOrder:    80,
	})
	if err != nil {
		t.Fatal(err)
	}

	orderID, err := pos.EnsureOrder(ctx, pool, "table-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pos.StartOrderFreeFlow(ctx, pool, pos.ManualGateway{}, orderID, ruleID, 2, "cash", "", "rep-ff-1", ui.RoleManager); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, orderID, kegID, 330); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, orderID, kegID, 330); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddRetailOrderItem(ctx, pool, orderID, retailID); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, orderID)
	if _, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, orderID, ids, pos.PayOptions{
		Method:         "qr",
		IdempotencyKey: "rep-ff-pay",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pos.EndOrderFreeFlow(ctx, pool, orderID); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	start := platform.BusinessDayStart(now)
	end := start.AddDate(0, 0, 1)
	tx, err := beginReadOnlyTimeoutTx(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	sales, err := LoadSalesInsights(ctx, tx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	// 畅饮收入 20000 计入桶装营业额，2 杯成本 660；零售 3000 成本 1000
	if sales.Draft.Revenue != 20000 || sales.Draft.Qty != 2 || sales.Draft.Cost != 660 ||
		sales.Retail.Revenue != 3000 || sales.Retail.Cost != 1000 ||
		sales.Current.Revenue != 23000 || sales.Current.Cost != 1660 {
		t.Fatalf("畅饮销售口径不对: %+v", sales)
	}
	topRev := int64(0)
	for _, it := range sales.Top {
		topRev += it.Revenue
	}
	if topRev != sales.Current.Revenue {
		t.Fatalf("Top 榜单营收 (%d) 应与总营业额 (%d) 严格对账: %+v", topRev, sales.Current.Revenue, sales.Top)
	}

	posIn, err := LoadPOSInsights(ctx, tx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if posIn.Received != 23000 || posIn.Orders != 1 {
		t.Fatalf("POSInsights 不对: %+v", posIn)
	}

	li, err := LoadLoyaltyInsights(ctx, tx, start, end, now)
	if err != nil {
		t.Fatal(err)
	}
	if li.DiscountTotal != 0 || li.FreeFlowRevenueCents != 20000 || li.FreeFlowCups != 2 || li.ExternalReceivedCents != 23000 {
		t.Fatalf("LoyaltyInsights 畅饮统计不对: %+v", li)
	}
	_ = tx.Rollback(ctx)

	recOrd, _, unpaid, _, err := LoadRecordDetail(ctx, pool, orderID)
	if err != nil {
		t.Fatal(err)
	}
	if recOrd.Total != 23000 || recOrd.Paid != 23000 || recOrd.Pending != 0 || recOrd.Discount != 0 ||
		recOrd.Status != "settled" || len(unpaid) != 0 {
		t.Fatalf("畅饮订单审计明细不对: order=%+v unpaid=%d", recOrd, len(unpaid))
	}
}
