package report

import (
	"context"
	"testing"
	"time"

	"pourops/internal/loyalty"
	"pourops/internal/platform"
	"pourops/internal/pos"
	"pourops/internal/testutil"
	"pourops/internal/ui"
	"pourops/migrations"
)

func TestLoyaltyReportReconciliationAndOrderRecords(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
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

	// M3 回归：验证纯包月折扣月卡（无免单杯）的 PassSavedCents 也能从 payments.pass_discount_cents 正确统计
	discMemberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "折扣卡会员", "13800009999")
	if err != nil {
		t.Fatal(err)
	}
	discPlanID, err := loyalty.SavePassPlan(mgrCtx, pool, loyalty.PassPlan{
		Name: "包月9折卡", PriceCents: 9900, DurationDays: 31, Scope: "all", BenefitType: "discount", DiscountBPS: 9000, Active: true, SortOrder: 90,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.IssuePass(mgrCtx, pool, discMemberID, discPlanID, "cash", "买折扣卡", "ps-disc-1"); err != nil {
		t.Fatal(err)
	}
	ord2, err := pos.EnsureOrder(mgrCtx, pool, "bar-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := pos.AddOrderItem(mgrCtx, pool, ord2, "retail", retail, "薯片 原味", 3000, 0); err != nil {
		t.Fatal(err)
	}
	ids2 := unpaidIDs(t, pool, ord2)
	if _, err := pos.PayItemsWithOptions(mgrCtx, pool, pos.ManualGateway{}, ord2, ids2, pos.PayOptions{
		MemberID: &discMemberID, UsePass: true, Method: "cash", IdempotencyKey: "pay-disc-pass",
	}); err != nil {
		t.Fatal(err)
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
	// ord1 月卡核销 1 杯折算营收 + 零售折后 2550（其中储值赠金折让 232）+ ord2 零售 9 折 2700：
	// 桶装确认营收 = passRec，零售 = 5250，赠金折让 = 232，净营业额 = passRec + 5250 - 232。
	var wantPassRec int64
	if err := tx.QueryRow(mgrCtx, `select coalesce(sum(recognized_cents), 0)::bigint from member_pass_usages where voided_at is null`).Scan(&wantPassRec); err != nil {
		t.Fatal(err)
	}
	const wantBonusDisc int64 = 232 // 2550 - round(2550 * 20000 / 22000)
	if wantPassRec <= 0 || sales.PassRecognizedCents != wantPassRec || sales.Draft.Revenue != wantPassRec ||
		sales.Retail.Revenue != 5250 || sales.BonusDiscountCents != wantBonusDisc ||
		sales.Current.Revenue != wantPassRec+5250-wantBonusDisc || sales.UncostedCups != 1 {
		t.Fatalf("权责发生营业额/月卡折算/赠金折让口径不对: wantPassRec=%d actual=%+v", wantPassRec, sales)
	}

	li, err := LoadLoyaltyInsights(mgrCtx, tx, start, end, now)
	if err != nil {
		t.Fatal(err)
	}
	// ord1 免杯让利 5800 + 手工 450 = 6250；ord2 包月折扣让利 300 -> 总让利 6550，月卡共省 6100，免杯 1 杯
	wantPassSales := int64(plans[0].PriceCents) + 9900
	if li.DiscountTotal != 6550 || li.PassCupsRedeemed != 1 || li.PassSavedCents != 6100 ||
		li.PassRecognizedCents != wantPassRec || li.BonusDiscountCents != wantBonusDisc ||
		li.BalanceConsumedCents != 2550 || li.ExternalReceivedCents != 2700 ||
		li.RechargeCashCents != 20000 || li.RechargeBonusCents != 2000 ||
		li.PassSalesCashCents != wantPassSales || li.TotalCashInflowCents() != 2700+20000+wantPassSales {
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
	pool := testutil.NewTestPool(t, migrations.FS)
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
	if _, err := pos.StartOrderFreeFlow(ctx, pool, pos.ManualGateway{}, orderID, ruleID, pos.FreeFlowStartOptions{
		Method: "cash", IdempotencyKey: "rep-ff-1", ActorRole: ui.RoleManager,
	}); err != nil {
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
	// 单人畅饮收入 10000 计入桶装营业额，2 杯成本 660；零售 3000 成本 1000
	if sales.Draft.Revenue != 10000 || sales.Draft.Qty != 2 || sales.Draft.Cost != 660 ||
		sales.Retail.Revenue != 3000 || sales.Retail.Cost != 1000 ||
		sales.Current.Revenue != 13000 || sales.Current.Cost != 1660 {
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
	if posIn.Received != 13000 || posIn.Orders != 1 || posIn.Payments != 2 {
		t.Fatalf("POSInsights 不对: %+v", posIn)
	}

	li, err := LoadLoyaltyInsights(ctx, tx, start, end, now)
	if err != nil {
		t.Fatal(err)
	}
	if li.DiscountTotal != 0 || li.FreeFlowRevenueCents != 10000 || li.FreeFlowCups != 2 || li.ExternalReceivedCents != 13000 {
		t.Fatalf("LoyaltyInsights 畅饮统计不对: %+v", li)
	}
	_ = tx.Rollback(ctx)

	recOrd, checkouts, unpaid, _, err := LoadRecordDetail(ctx, pool, orderID)
	if err != nil {
		t.Fatal(err)
	}
	if recOrd.Gross != 13000 || recOrd.Discount != 0 || recOrd.Total != 13000 || recOrd.Gross-recOrd.Discount != recOrd.Total ||
		recOrd.Paid != 13000 || recOrd.Pending != 0 ||
		recOrd.Status != "settled" || len(unpaid) != 0 || len(recOrd.FreeFlows) != 1 || recOrd.FreeFlows[0].RecordedCups != 2 {
		t.Fatalf("畅饮订单审计明细不对（需满足 Gross-Discount==Total）: order=%+v unpaid=%d", recOrd, len(unpaid))
	}
	if len(checkouts) != 2 || checkouts[1].Payment.EffectiveDiscount() != 0 || checkouts[1].Payment.FreeFlowDiscount != 9000 {
		t.Fatalf("畅饮付款卡片让利口径不对: %+v", checkouts)
	}

	// 追加一张纯 ¥0 畅饮出酒记账单，验证 POSInsights.Payments 与分时段笔数均排除 ¥0 method='free_flow' 记账行
	orderID2, err := pos.EnsureOrder(ctx, pool, "table-2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pos.StartOrderFreeFlow(ctx, pool, pos.ManualGateway{}, orderID2, ruleID, pos.FreeFlowStartOptions{
		Method: "cash", IdempotencyKey: "rep-ff-2-start", ActorRole: ui.RoleManager,
	}); err != nil {
		t.Fatal(err)
	}
	posBeforePour := loadPOSInsightsSnapshot(t, pool, start, end)
	if posBeforePour.Received != 23000 || posBeforePour.Orders != 2 || posBeforePour.Payments != 3 {
		t.Fatalf("开通第二张畅饮后 POSInsights 应为 received=23000 orders=2 payments=3，实际 %+v", posBeforePour)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, orderID2, kegID, 330); err != nil {
		t.Fatal(err)
	}
	pourRes, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, orderID2, unpaidIDs(t, pool, orderID2), pos.PayOptions{
		Method:         "cash",
		IdempotencyKey: "rep-ff-2-pour",
	})
	if err != nil {
		t.Fatalf("纯畅饮 ¥0 记账失败: %v", err)
	}
	if pourRes.AmountCents != 0 || pourRes.Method != "free_flow" {
		t.Fatalf("纯畅饮记账应为 ¥0 且 method=free_flow，实际 %+v", pourRes)
	}

	posAfterPour := loadPOSInsightsSnapshot(t, pool, start, end)
	var hourPayments int64
	for _, h := range posAfterPour.Hours {
		hourPayments += h.Payments
	}
	if posAfterPour.Received != 23000 || posAfterPour.Orders != 2 || posAfterPour.Payments != 3 || hourPayments != 3 {
		t.Fatalf("纯 ¥0 free_flow 出酒记账不应增加 POSInsights.Payments 或分时段笔数，实际 pos=%+v hourPayments=%d", posAfterPour, hourPayments)
	}
	recOrd2, _, _, _, err := LoadRecordDetail(ctx, pool, orderID2)
	if err != nil {
		t.Fatal(err)
	}
	if recOrd2.Gross != 10000 || recOrd2.Discount != 0 || recOrd2.Total != 10000 || recOrd2.Gross-recOrd2.Discount != recOrd2.Total {
		t.Fatalf("纯畅饮单 Gross-Discount==Total 校验失败: %+v", recOrd2)
	}
}

func TestLoyaltyInsightsBalancePassBuyAndAdjust(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	retailID := seedRetail(t, pool, 3000, 1000, 10)
	memberID, err := loyalty.QuickCreateMember(ctx, pool, "储值买卡与调账会员", "13800007777")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(ctx, pool, memberID, 50000, 5000, "qr", "首充", "rc-bal-pass-1"); err != nil {
		t.Fatal(err)
	}

	balPlanID, err := loyalty.SavePassPlan(ctx, pool, loyalty.PassPlan{
		Name: "储值购月卡测试", PriceCents: 19900, DurationDays: 31, Scope: "beer",
		BenefitType: "free_quota", DailyLimit: 1, Active: true, SortOrder: 91,
	})
	if err != nil {
		t.Fatal(err)
	}
	cashPlanID, err := loyalty.SavePassPlan(ctx, pool, loyalty.PassPlan{
		Name: "现金购月卡测试", PriceCents: 9900, DurationDays: 31, Scope: "all",
		BenefitType: "discount", DiscountBPS: 9000, Active: true, SortOrder: 92,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 储值余额购月卡（19900）：独立计入 BalancePassBuyCents，不混入 POS BalanceConsumedCents，也不计入 PassSalesCashCents
	if _, err := loyalty.IssuePass(ctx, pool, memberID, balPlanID, "balance", "余额购卡", "ps-bal-buy-1"); err != nil {
		t.Fatalf("储值余额购月卡失败: %v", err)
	}
	// 2. 现金购月卡（9900）：计入 PassSalesCashCents
	if _, err := loyalty.IssuePass(ctx, pool, memberID, cashPlanID, "cash", "现金购卡", "ps-cash-buy-1"); err != nil {
		t.Fatalf("现金购月卡失败: %v", err)
	}
	// 3. 普通储值消费（3000）：仅计 POS 储值扣款 BalanceConsumedCents = 3000（与余额购卡 19900 拆清）
	orderID, err := pos.EnsureOrder(ctx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := pos.AddRetailOrderItem(ctx, pool, orderID, retailID); err != nil {
		t.Fatal(err)
	}
	if _, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, orderID, unpaidIDs(t, pool, orderID), pos.PayOptions{
		MemberID:       &memberID,
		Method:         "balance",
		IdempotencyKey: "pay-bal-retail-1",
	}); err != nil {
		t.Fatalf("储值结账失败: %v", err)
	}
	// 4. 人工余额调账（+2500 与 -1000，净调账 +1500）
	if err := loyalty.AdjustMemberBalance(ctx, pool, memberID, 2500, "系统补偿"); err != nil {
		t.Fatal(err)
	}
	if err := loyalty.AdjustMemberBalance(ctx, pool, memberID, -1000, "手工扣减"); err != nil {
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

	li, err := LoadLoyaltyInsights(ctx, tx, start, end, now)
	if err != nil {
		t.Fatal(err)
	}
	if li.BalancePassBuyCents != 19900 || li.BalanceConsumedCents != 3000 ||
		li.BalancePassBuyText() != "¥ 199" || li.BonusDiscountCents != 273 ||
		li.PassSalesCashCents != 9900 || li.BalanceAdjustCents != 1500 ||
		li.RechargeCashCents != 50000 || li.RechargeBonusCents != 5000 ||
		li.ExternalReceivedCents != 0 || li.TotalCashInflowCents() != 59900 ||
		li.TotalBalanceLiability != 33600 || li.PassDeferredLiabilityCents != 29800 {
		t.Fatalf("LoyaltyInsights 储值购卡与余额调账口径不对: %+v", li)
	}
}
