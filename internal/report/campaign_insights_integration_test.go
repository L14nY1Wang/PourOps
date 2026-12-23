package report

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pourops/internal/inventory"
	"pourops/internal/loyalty"
	"pourops/internal/platform"
	"pourops/internal/pos"
	"pourops/internal/settings"
	"pourops/internal/testutil"
	"pourops/internal/ui"
	"pourops/migrations"
	"pourops/web"
)

// TestCampaignInsightsPassPlansFreeFlowsDiscountsStoredValue 全链路覆盖：
//   - 月卡按杯折算（含多酒款核销无损分摊）+ 纯折扣卡按重叠天数线性折算 + 过期余值结转 + 退卡扣减 + 期末递延负债；
//   - 畅饮活动真实出酒成本（含混合结账不串入非畅饮酒款成本）、Sales.Top 真实成本、Audience 按毫升权重对齐；
//   - 四类折扣规则（percent / fixed / round_down / comp）关联真实啤酒与零售成本；
//   - 储值本金/赠金拆分、营销折让扣减净营收、当前本金与赠金负债快照；
//   - 退款与作废记录在全部报表模块中一致剔除。
func TestCampaignInsightsPassPlansFreeFlowsDiscountsStoredValue(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), ui.RoleBoss)

	// 准备两款有明确成本的在售精酿（10000ml / 10000分 -> 1 分/ml；10000ml / 20000分 -> 2 分/ml）与一款零售品
	var ipaBeerID, ipaKegID, lagerBeerID, lagerKegID int64
	if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, style, category, price_330, on_screen)
		values ('1', '雾厂', '雾IPA', 'Hazy IPA', 'IPA', 5000, true) returning id`).Scan(&ipaBeerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 10000, 10000, now(), now()) returning id`, ipaBeerID).Scan(&ipaKegID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, style, category, price_330, on_screen)
		values ('2', '雪厂', '雪拉格', 'Lager', '拉格', 4000, true) returning id`).Scan(&lagerBeerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 10000, 20000, now(), now()) returning id`, lagerBeerID).Scan(&lagerKegID); err != nil {
		t.Fatal(err)
	}
	retailID := seedRetail(t, pool, 3000, 1200, 20)

	// 1. 会员与月卡方案：
	//   A) 免单杯数卡：¥100 / 10杯（每杯折算 ¥10 = 1000 分），用于核销 2 杯（1 杯 IPA + 1 杯拉格）
	//   B) 纯折扣卡：¥93 / 31天（每天 ¥3 = 300 分），测算 10 天窗口线性折算 = 3000 分、期末递延 = 6300 分
	//   C) 过期结转卡：¥100 / 10杯，已核销 3000 分，期内到期未作废 -> Breakage = 7000 分
	//   D) 退卡验证：¥100 现金办卡后退 ¥60 -> 净售卡实付 = ¥40，退卡额 = ¥60
	memberID, err := loyalty.QuickCreateMember(ctx, pool, "活动测试会员", "13900001111")
	if err != nil {
		t.Fatal(err)
	}
	// 储值：实充 10000 + 赠金 2500（本金占比 80%，赠金占比 20%）
	if _, err := loyalty.RechargeMember(ctx, pool, memberID, 10000, 2500, "qr", "活动首充", "ci-rc-1"); err != nil {
		t.Fatal(err)
	}

	quotaPlanID, err := loyalty.SavePassPlan(ctx, pool, loyalty.PassPlan{
		Name: "精酿10杯卡", PriceCents: 10000, DurationDays: 31, Scope: "beer",
		BenefitType: "free_quota", DailyLimit: 5, TotalLimit: 10, Active: true, SortOrder: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	discPlanID, err := loyalty.SavePassPlan(ctx, pool, loyalty.PassPlan{
		Name: "包月9折尊享卡", PriceCents: 9300, DurationDays: 31, Scope: "all",
		BenefitType: "discount", DiscountBPS: 9000, Active: true, SortOrder: 20,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 办一张免单杯数卡（现金）并在同一笔 POS 结账中核销 1 杯 IPA(330ml, cost=330) + 1 杯拉格(330ml, cost=660)
	quotaPass, err := loyalty.IssuePass(ctx, pool, memberID, quotaPlanID, "cash", "买10杯卡", "ci-pass-q1")
	if err != nil {
		t.Fatal(err)
	}
	ordPass, err := pos.EnsureOrder(ctx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, ordPass, ipaKegID, 330); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, ordPass, lagerKegID, 330); err != nil {
		t.Fatal(err)
	}
	passPayRes, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ordPass, unpaidIDs(t, pool, ordPass), pos.PayOptions{
		MemberID:       &memberID,
		MemberPassID:   &quotaPass.Pass.ID,
		UsePass:        true,
		Method:         "cash",
		IdempotencyKey: "ci-pay-pass-1",
	})
	if err != nil {
		t.Fatalf("月卡核销结账失败: %v", err)
	}
	if passPayRes.PassCupsUsed != 2 {
		t.Fatalf("PassCupsUsed = %d, want 2", passPayRes.PassCupsUsed)
	}

	// 再办一张同方案免单杯数卡并退卡 ¥60（验证 RefundedCents / SalesCashCents 扣除退卡额）
	member2ID, err := loyalty.QuickCreateMember(ctx, pool, "退卡会员", "13900002222")
	if err != nil {
		t.Fatal(err)
	}
	refundPass, err := loyalty.IssuePass(ctx, pool, member2ID, quotaPlanID, "cash", "买卡待退", "ci-pass-q2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RefundPass(ctx, pool, refundPass.Pass.ID, 6000, "客人临时出差"); err != nil {
		t.Fatalf("退卡失败: %v", err)
	}

	// 另造一张同方案到期卡（starts 35 天前，expires 落在今天营业日内，已核销 3000 分 -> Breakage = 7000 分）
	now := time.Now()
	todayStart := platform.BusinessDayStart(now)
	todayEnd := todayStart.AddDate(0, 0, 1)
	execSQL(t, pool, `insert into member_passes
		(member_id, plan_id, plan_name, scope, benefit_type, daily_limit, total_limit, price_cents, pay_method,
		 starts_at, expires_at, duration_days, used_total, recognized_cents, status, created_at)
		values ($1, $2, '精酿10杯卡', 'beer', 'free_quota', 5, 10, 10000, 'cash',
		        $3, $4, 31, 3, 3000, 'active', $3)`,
		member2ID, quotaPlanID, todayStart.AddDate(0, 0, -31), todayStart.Add(2*time.Hour))

	// 纯折扣卡：精确锚定 starts_at = todayStart，expires_at = todayStart + 31天（查询窗口 [todayStart, todayStart+10天) 时重叠 10/31）
	discPass, err := loyalty.IssuePass(ctx, pool, member2ID, discPlanID, "qr", "买纯折扣卡", "ci-pass-d1")
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update member_passes set starts_at=$2, expires_at=$3, created_at=$2 where id=$1`,
		discPass.Pass.ID, todayStart, todayStart.AddDate(0, 0, 31))

	// 2. 畅饮活动：实收 9900（仅限 1-2 号酒头），喝 2 杯 IPA(660ml, cost=660) + 1 杯拉格(330ml, cost=660) -> 总成本 1320，利润 8580
	//    同时在同一张畅饮桌再加 1 份零售（验证混合结账不把非畅饮项混进畅饮成本）
	ffRuleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "晚间单人畅饮99", Kind: "free_flow", FixedCents: 9900,
		AllowedTaps: "1-2", MaxUnitCents: 6000, AllowStaff: true, Active: true, SortOrder: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	ordFF, err := pos.EnsureOrder(ctx, pool, "table-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pos.StartOrderFreeFlow(ctx, pool, pos.ManualGateway{}, ordFF, ffRuleID, pos.FreeFlowStartOptions{
		Method: "qr", IdempotencyKey: "ci-ff-start-1", ActorRole: ui.RoleBoss,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, ordFF, ipaKegID, 330); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, ordFF, ipaKegID, 330); err != nil {
		t.Fatal(err)
	}
	if err := pos.AddBeerOrderItem(ctx, pool, ordFF, lagerKegID, 330); err != nil {
		t.Fatal(err)
	}
	if _, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ordFF, unpaidIDs(t, pool, ordFF), pos.PayOptions{
		Method: "qr", IdempotencyKey: "ci-ff-pour-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pos.EndOrderFreeFlow(ctx, pool, ordFF); err != nil {
		t.Fatal(err)
	}

	// 3. 四类折扣规则（percent / fixed / round_down / comp）+ 储值余额消费（含 20% 赠金）
	pctRuleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "活动8折", Kind: "percent", DiscountBPS: 8000, Scope: "all", AllowStaff: true, Active: true, SortOrder: 40,
	})
	if err != nil {
		t.Fatal(err)
	}
	fixRuleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "满减10元", Kind: "fixed", FixedCents: 1000, Scope: "all", AllowStaff: true, Active: true, SortOrder: 41,
	})
	if err != nil {
		t.Fatal(err)
	}
	roundRuleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "抹零到10元", Kind: "round_down", RoundUnitCents: 1000, Scope: "all", AllowStaff: true, Active: true, SortOrder: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	compRuleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "活动测试免单", Kind: "comp", Scope: "all", AllowStaff: false, Active: true, SortOrder: 43,
	})
	if err != nil {
		t.Fatal(err)
	}

	// (3a) percent 8折：1 杯 IPA(5000, cost=330) + 1 份零售(3000, cost=1200) -> 原价 8000, 折 1600, 实收 6400（储值余额付：本金 5120 + 赠金 1280）
	ordPct, _ := pos.EnsureOrder(ctx, pool, "bar-2")
	_ = pos.AddBeerOrderItem(ctx, pool, ordPct, ipaKegID, 330)
	_ = pos.AddRetailOrderItem(ctx, pool, ordPct, retailID)
	pctRes, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ordPct, unpaidIDs(t, pool, ordPct), pos.PayOptions{
		MemberID: &memberID, DiscountRuleID: &pctRuleID, Method: "balance", IdempotencyKey: "ci-pay-pct",
	})
	if err != nil {
		t.Fatalf("percent 规则结账失败: %v", err)
	}
	if pctRes.AmountCents != 6400 || pctRes.ManualDiscountCents != 1600 {
		t.Fatalf("pctRes = %+v", pctRes)
	}

	// (3b) fixed 减 10 元：1 杯拉格(4000, cost=660) -> 原价 4000, 折 1000, 实收 3000（现金）
	ordFix, _ := pos.EnsureOrder(ctx, pool, "bar-3")
	_ = pos.AddBeerOrderItem(ctx, pool, ordFix, lagerKegID, 330)
	if _, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ordFix, unpaidIDs(t, pool, ordFix), pos.PayOptions{
		DiscountRuleID: &fixRuleID, Method: "cash", IdempotencyKey: "ci-pay-fix",
	}); err != nil {
		t.Fatal(err)
	}

	// (3c) round_down 抹零：1 杯 IPA(5000 -> 手工改价 5500? 直接用 5500 单价零售或啤酒): 1 杯 IPA(5000)+1 份 3000? 用 1 份 3500 零售 -> 抹到 3000
	retail35 := seedRetail(t, pool, 3500, 1000, 10)
	ordRnd, _ := pos.EnsureOrder(ctx, pool, "table-2")
	_ = pos.AddRetailOrderItem(ctx, pool, ordRnd, retail35)
	if _, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ordRnd, unpaidIDs(t, pool, ordRnd), pos.PayOptions{
		DiscountRuleID: &roundRuleID, Method: "card", IdempotencyKey: "ci-pay-rnd",
	}); err != nil {
		t.Fatal(err)
	}

	// (3d) comp 免单：1 杯 IPA(5000, cost=330) -> 原价 5000, 折 5000, 实收 0, 成本 330, 毛利 -330
	ordComp, _ := pos.EnsureOrder(ctx, pool, "table-3")
	_ = pos.AddBeerOrderItem(ctx, pool, ordComp, ipaKegID, 330)
	if _, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ordComp, unpaidIDs(t, pool, ordComp), pos.PayOptions{
		DiscountRuleID: &compRuleID, Method: "cash", IdempotencyKey: "ci-pay-comp",
	}); err != nil {
		t.Fatal(err)
	}

	// (3e) 再造一笔已退款的 fixed 规则单（标记 payments.refunded_at + keg_pours.voided_at），验证全报表彻底剔除！
	ordRef, _ := pos.EnsureOrder(ctx, pool, "table-4")
	_ = pos.AddBeerOrderItem(ctx, pool, ordRef, lagerKegID, 330)
	refRes, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ordRef, unpaidIDs(t, pool, ordRef), pos.PayOptions{
		DiscountRuleID: &fixRuleID, Method: "cash", IdempotencyKey: "ci-pay-ref",
	})
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update payments set refunded_cents=amount_cents, refunded_at=now() where id=$1`, refRes.PaymentID)
	execSQL(t, pool, `update keg_pours set voided_at=now() where payment_id=$1`, refRes.PaymentID)

	// === 验证 10 天窗口 [todayStart, todayStart+10d) 的 CampaignInsights ===
	tenDayEnd := todayStart.AddDate(0, 0, 10)
	tx, err := beginReadOnlyTimeoutTx(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	ci, err := LoadCampaignInsights(ctx, tx, todayStart, tenDayEnd)
	if err != nil {
		t.Fatalf("LoadCampaignInsights 失败: %v", err)
	}
	if !ci.HasData {
		t.Fatal("CampaignInsights.HasData 应为 true")
	}
	if len(ci.PassPlans) != 2 {
		t.Fatalf("PassPlans 应为 2 个方案，实际 %+v", ci.PassPlans)
	}

	var gotQuota, gotDisc *PassPlanCampaignRow
	for i := range ci.PassPlans {
		switch ci.PassPlans[i].PlanName {
		case "精酿10杯卡":
			gotQuota = &ci.PassPlans[i]
		case "包月9折尊享卡":
			gotDisc = &ci.PassPlans[i]
		}
	}
	if gotQuota == nil || gotDisc == nil {
		t.Fatalf("缺少预期月卡方案行: %+v", ci.PassPlans)
	}
	// 精酿10杯卡：
	//   IssuedCount = 2（quotaPass + refundPass；到期卡 created_at 在 31 天前不计本期售卡）
	//   SalesCashCents = 20000 - 6000 = 14000, RefundedCents = 6000
	//   RedeemedCups = 2, RecognizedCents = 2000（10000/10 * 2）
	//   BreakageCents = 7000（到期卡 10000 - 3000）
	//   PourCostCents = 330 (IPA) + 660 (Lager) = 990
	//   NetProfitCents = 2000 + 7000 - 990 = 8010
	//   DeferredLiabilityCents = 10000 - 2000 = 8000（仅 quotaPass 在效，refundPass 已退卡，到期卡已过期）
	if gotQuota.IssuedCount != 2 || gotQuota.SalesCashCents != 14000 || gotQuota.RefundedCents != 6000 ||
		gotQuota.RedeemedCups != 2 || gotQuota.RecognizedCents != 2000 || gotQuota.BreakageCents != 7000 ||
		gotQuota.PourCostCents != 990 || gotQuota.NetProfitCents != 8010 || gotQuota.DeferredLiabilityCents != 8000 {
		t.Fatalf("免单杯数卡统计不对: %+v", *gotQuota)
	}
	if gotQuota.BenefitTypeLabel() != "免单杯数卡" || gotQuota.MarginText() != "89.0%" {
		t.Fatalf("免单杯数卡格式化不对: label=%q margin=%q", gotQuota.BenefitTypeLabel(), gotQuota.MarginText())
	}

	// 包月9折尊享卡（纯折扣卡）：10/31 天线性折算 = 3000 分，期末递延 = 6300 分，Breakage = 0，PourCost = 0
	if gotDisc.IssuedCount != 1 || gotDisc.SalesCashCents != 9300 || gotDisc.RefundedCents != 0 ||
		gotDisc.RecognizedCents != 3000 || gotDisc.BreakageCents != 0 || gotDisc.PourCostCents != 0 ||
		gotDisc.NetProfitCents != 3000 || gotDisc.DeferredLiabilityCents != 6300 {
		t.Fatalf("纯折扣卡线性折算/递延不对: %+v", *gotDisc)
	}
	if gotDisc.RecognizedCents+gotDisc.DeferredLiabilityCents != 9300 {
		t.Fatalf("纯折扣卡确认+递延应守恒等于原价 9300，实际 %d + %d", gotDisc.RecognizedCents, gotDisc.DeferredLiabilityCents)
	}

	// 畅饮活动检查
	if len(ci.FreeFlows) != 1 {
		t.Fatalf("FreeFlows 应有 1 条，实际 %+v", ci.FreeFlows)
	}
	ff := ci.FreeFlows[0]
	if ff.RuleName != "晚间单人畅饮99" || ff.Sessions != 1 || ff.RevenueCents != 9900 ||
		ff.Cups != 3 || ff.ML != 990 || ff.PourCostCents != 1320 || ff.NetProfitCents != 8580 ||
		ff.AvgCupsText() != "3.0 杯/人" {
		t.Fatalf("畅饮活动统计不对: %+v", ff)
	}

	// 四类折扣规则检查（已退款的 fixed 订单必须被排除）
	if len(ci.Discounts) != 4 {
		t.Fatalf("Discounts 应有 4 条规则，实际 %+v", ci.Discounts)
	}
	discByKind := make(map[string]DiscountCampaignRow, 4)
	for _, d := range ci.Discounts {
		discByKind[d.Kind] = d
	}
	if d := discByKind["percent"]; d.UseCount != 1 || d.GrossCents != 8000 || d.DiscountCents != 1600 ||
		d.NetRevenueCents != 6400 || d.CostCents != 1530 || d.NetProfitCents != 4870 {
		t.Fatalf("percent 折扣统计不对: %+v", d)
	}
	if d := discByKind["fixed"]; d.UseCount != 1 || d.GrossCents != 4000 || d.DiscountCents != 1000 ||
		d.NetRevenueCents != 3000 || d.CostCents != 660 || d.NetProfitCents != 2340 {
		t.Fatalf("fixed 折扣统计不对（退款单应被排除）: %+v", d)
	}
	if d := discByKind["round_down"]; d.UseCount != 1 || d.GrossCents != 3500 || d.DiscountCents != 500 ||
		d.NetRevenueCents != 3000 || d.CostCents != 1000 || d.NetProfitCents != 2000 {
		t.Fatalf("round_down 折扣统计不对: %+v", d)
	}
	if d := discByKind["comp"]; d.UseCount != 1 || d.GrossCents != 5000 || d.DiscountCents != 5000 ||
		d.NetRevenueCents != 0 || d.CostCents != 330 || d.NetProfitCents != -330 {
		t.Fatalf("comp 免单统计不对: %+v", d)
	}

	// 储值与赠金专项检查：充 10000 送 2500，消费 6400（本金 5120 + 赠金 1280），剩余本金 4880 + 赠金 1220
	sv := ci.StoredValue
	if sv.RechargeCount != 1 || sv.RechargeCashCents != 10000 || sv.BonusGrantedCents != 2500 ||
		sv.PrincipalConsumedCents != 5120 || sv.BonusConsumedCents != 1280 ||
		sv.CurrentPrincipalLiabilityCents != 4880 || sv.CurrentBonusBalanceCents != 1220 {
		t.Fatalf("储值与赠金专项统计不对: %+v", sv)
	}

	// 活动总汇总核对
	wantTotalRec := (2000 + 7000) + 3000 + 9900 + (6400 + 3000 + 3000 + 0)
	wantTotalCost := 990 + 0 + 1320 + (1530 + 660 + 1000 + 330)
	if ci.TotalRecognizedCents != int64(wantTotalRec) || ci.TotalCostCents != int64(wantTotalCost) ||
		ci.TotalProfitCents != int64(wantTotalRec-wantTotalCost) {
		t.Fatalf("CampaignInsights 总汇总不对: rec=%d/%d cost=%d/%d profit=%d",
			ci.TotalRecognizedCents, wantTotalRec, ci.TotalCostCents, wantTotalCost, ci.TotalProfitCents)
	}

	// === 验证当日 SalesInsights 与 AudienceInsights 严格对齐 ===
	sales, err := LoadSalesInsights(ctx, tx, todayStart, todayEnd)
	if err != nil {
		t.Fatal(err)
	}
	aud, err := LoadAudienceInsights(ctx, tx, todayStart, todayEnd, platform.DefaultBeerCategories)
	if err != nil {
		t.Fatal(err)
	}

	// 桶装确认营收 = 4000(pct IPA 5000*0.8) + 3000(fix Lager) + 0(comp IPA) + 9900(畅饮) + 2000(月卡2杯折算) = 18900
	if sales.PassRecognizedCents != 2000 || sales.BonusDiscountCents != 1280 || sales.Draft.Revenue != 18900 {
		t.Fatalf("Sales 桶装/月卡/赠金折让不对: draft=%+v passRec=%d bonus=%d",
			sales.Draft, sales.PassRecognizedCents, sales.BonusDiscountCents)
	}
	// 零售确认营收 = 2400(pct retail 3000*0.8) + 3000(round_down retail) = 5400
	// 净营业额 = 18900 + 5400 - 1280(赠金折让) = 23020
	if sales.Retail.Revenue != 5400 || sales.Current.Revenue != 23020 {
		t.Fatalf("Sales 零售/净营收不对: retail=%+v current=%+v", sales.Retail, sales.Current)
	}

	// AudienceInsights 必须与 Sales.Draft.Revenue 严格对账（畅饮按 660ml:330ml = 2:1 分配 6600/3300 + 月卡 1000/1000）
	if aud.TotalRevenue != sales.Draft.Revenue || aud.TotalCups != sales.Draft.Qty {
		t.Fatalf("Audience(%d 分 / %d 杯) 与 Sales.Draft(%d 分 / %d 杯) 未对齐",
			aud.TotalRevenue, aud.TotalCups, sales.Draft.Revenue, sales.Draft.Qty)
	}
	audRevByCat := map[string]int64{}
	for _, seg := range aud.Segments {
		audRevByCat[seg.Category] = seg.Revenue
	}
	// IPA = 4000(pct) + 6600(畅饮2/3) + 1000(月卡1/2) = 11600
	// 拉格 = 3000(fix) + 3300(畅饮1/3) + 1000(月卡1/2) = 7300
	if audRevByCat["IPA"] != 11600 || audRevByCat["拉格"] != 7300 {
		t.Fatalf("Audience 分类分摊营收不对: %+v", audRevByCat)
	}

	// 验证 Sales.Top 中畅饮项带真实出酒成本 1320，且两款桶装酒款纳入月卡折算营收
	var foundFFTop, foundIPATop bool
	for _, top := range sales.Top {
		if top.Name == "晚间单人畅饮99" {
			foundFFTop = true
			if top.Revenue != 9900 || top.Cost != 1320 {
				t.Fatalf("Sales.Top 畅饮项真实成本不对: %+v", top)
			}
		}
		if top.Name == "雾厂 · 雾IPA" {
			foundIPATop = true
			// IPA 直接实收 4000 + 月卡折算 1000 = 5000
			if top.Revenue != 5000 {
				t.Fatalf("Sales.Top 雾IPA 应纳入月卡折算营收 1000（合计 5000），实际 %+v", top)
			}
		}
	}
	if !foundFFTop || !foundIPATop {
		t.Fatalf("Sales.Top 缺少畅饮或 IPA 项: %+v", sales.Top)
	}
	_ = tx.Rollback(ctx)

	// 验证 /admin/analytics HTTP 处理器在同一只读快照中加载 Campaign 并返回 200
	cfg := settings.NewSettingsStore(pool, "PourOps")
	svc := NewService(pool, ui.MustRenderer(web.TemplatesFS, nil, cfg.Brand), cfg)
	rec := httptest.NewRecorder()
	svc.Analytics(rec, httptest.NewRequest(http.MethodGet, "/admin/analytics?period=today", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/analytics status = %d: %s", rec.Code, rec.Body.String())
	}

	// 验证订单详情页正确暴露退款状态与 CanRefund / Provider / Reference / MethodLabel
	_, refCheckouts, _, _, err := LoadRecordDetail(ctx, pool, ordRef)
	if err != nil {
		t.Fatal(err)
	}
	if len(refCheckouts) != 1 {
		t.Fatalf("退款订单详情 checkouts len = %d", len(refCheckouts))
	}
	rp := refCheckouts[0].Payment
	if rp.MethodLabel() != "现金" || rp.MethodText() != "现金" || rp.Provider != "manual" ||
		!rp.IsRefunded() || rp.RefundedCents != 3000 || rp.RefundedAt == nil || rp.CanRefund {
		t.Fatalf("已退款支付详情字段不对: %+v", rp)
	}
	_, okCheckouts, _, _, err := LoadRecordDetail(ctx, pool, ordFix)
	if err != nil {
		t.Fatal(err)
	}
	if len(okCheckouts) != 1 || !okCheckouts[0].Payment.CanRefund || okCheckouts[0].Payment.IsRefunded() {
		t.Fatalf("未退款支付 CanRefund 应为 true: %+v", okCheckouts)
	}
}

// TestFrozenKegCostAdjustmentsOverpourCreditAndManualAdjust 验证冻结结桶损耗分录（正数 finish_waste / manual_adjust / void_adjust 与负数 overpour_credit）。
func TestFrozenKegCostAdjustmentsOverpourCreditAndManualAdjust(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")
	ts := func(day, hour int) time.Time {
		return time.Date(2026, 8, day, hour, 0, 0, 0, platform.ReportZone)
	}

	var beerID, kegID int64
	if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, style, category, on_screen)
		values ('5', '精酿厂', '超容IPA', 'IPA', 'IPA', true) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	// 10000ml / 10000 分，实际超容倒出 11000ml（摊销成本 11000 分），结桶应冻结 -1000 分 overpour_credit
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 10000, 10000, $2, $2) returning id`, beerID, ts(5, 10)).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	txPour, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := inventory.AddPourTx(ctx, txPour, kegID, 22, 11000, 88000); err != nil {
		t.Fatal(err)
	}
	if err := txPour.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update keg_pours set poured_at=$2 where keg_id=$1`, kegID, ts(5, 20))

	if _, err := inventory.UntapBeerResult(ctx, pool, beerID); err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update kegs set finished_at=$2 where id=$1`, kegID, ts(6, 18))
	execSQL(t, pool, `update keg_cost_adjustments set occurred_at=$2 where keg_id=$1`, kegID, ts(6, 18))

	// 再手工追加一笔 +250 分 manual_adjust 在 6 号营业日
	if err := inventory.AdjustFinishedKegCost(ctx, pool, kegID, 250, "补充损耗差额"); err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update keg_cost_adjustments set occurred_at=$2 where keg_id=$1 and kind='manual_adjust'`, kegID, ts(6, 21))

	tx := beginTestTx(t, pool)
	sales, err := LoadSalesInsights(ctx, tx, ts(5, 7), ts(7, 7))
	if err != nil {
		t.Fatal(err)
	}
	// 5号出酒成本 11000，6号冻结调整净额 = -1000 + 250 = -750，两日合计桶装成本 = 10250
	if sales.FinishedWasteCost != -750 || sales.FinishedWasteCostText() != "-¥ 7.50" {
		t.Fatalf("负数超容冲回+手工调账净额不对: %d (%q)", sales.FinishedWasteCost, sales.FinishedWasteCostText())
	}
	if sales.Draft.Cost != 10250 || sales.Current.Cost != 10250 {
		t.Fatalf("桶装总成本 = %d / %d, want 10250", sales.Draft.Cost, sales.Current.Cost)
	}
	if len(sales.Trend) != 2 || sales.Trend[0].Cost != 11000 || sales.Trend[1].Cost != -750 {
		t.Fatalf("日趋势成本不对: %+v", sales.Trend)
	}
}

// TestOverviewStockValueActiveKegAndPausedRetail 验证 Overview.StockValue 计入未开桶、在售桶剩余未摊销成本与未归档有库存零售品（含 active=false）。
func TestOverviewStockValueActiveKegAndPausedRetail(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")

	var beerID, kegID int64
	if err := pool.QueryRow(ctx, `insert into beers (brewery, name, price_330)
		values ('资产厂', '在售世涛', 5000) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	// 1 桶未开桶（进价 80000）
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at)
		values ($1, 20000, 80000, now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	// 1 件手动停用的未归档零售品（库存 5 × 成本 600 = 3000）+ 1 件已归档商品（不计）
	pausedID := seedRetail(t, pool, 1500, 600, 5)
	execSQL(t, pool, `update retail_items set active=false where id=$1`, pausedID)
	archivedID := seedRetail(t, pool, 1500, 900, 10)
	execSQL(t, pool, `update retail_items set archived_at=now(), active=false where id=$1`, archivedID)

	beforeTap, err := LoadOverview(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if beforeTap.StockValue != 83000 || beforeTap.StockText() != "¥ 830" {
		t.Fatalf("开桶前 StockValue = %d (%s), want 83000", beforeTap.StockValue, beforeTap.StockText())
	}

	// 开桶上架后：库存资产必须保持 83000，绝不瞬间蒸发！
	if _, err := inventory.TapBeerResult(ctx, pool, beerID, "1", 20000, 80000); err != nil {
		t.Fatal(err)
	}
	afterTap, err := LoadOverview(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if afterTap.StockValue != 83000 {
		t.Fatalf("开桶瞬间资产不应蒸发: got %d, want 83000", afterTap.StockValue)
	}

	// 售出 5000ml（摊销成本 20000 分），剩余未摊销成本 60000 + 零售 3000 = 63000
	txPour, _ := pool.Begin(ctx)
	if err := inventory.AddPourTx(ctx, txPour, kegID, 10, 5000, 45000); err != nil {
		t.Fatal(err)
	}
	_ = txPour.Commit(ctx)
	// 追加一笔已作废出酒（不得扣减剩余库存成本）
	execSQL(t, pool, `insert into keg_pours (keg_id, cups, ml, amount_cents, cost_cents, voided_at)
		values ($1, 2, 1000, 9000, 4000, now())`, kegID)

	afterPour, err := LoadOverview(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if afterPour.StockValue != 63000 || afterPour.StockText() != "¥ 630" {
		t.Fatalf("售出后在售桶剩余未摊销库存不对: got %d (%s), want 63000", afterPour.StockValue, afterPour.StockText())
	}
}

// TestPOSInsightsMethodBreakdownMixedPaymentAndRefundExclusion 验证 POS 外部渠道拆分防混合支付串账、退款剔除及 Dashboard 合并扫描一致性。
func TestPOSInsightsMethodBreakdownMixedPaymentAndRefundExclusion(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")
	cst := platform.ReportZone
	start := time.Date(2026, 9, 1, 7, 0, 0, 0, cst)
	end := start.AddDate(0, 0, 1)

	// 1. 混合支付单：总额 10000，储值扣 6000 + 现金补差 4000（method='cash'），现金渠道必须只记 4000 而非 10000
	o1 := newPOSOrder(t, pool, "bar-1")
	execSQL(t, pool, `insert into payments (order_id, amount_cents, balance_paid_cents, external_paid_cents, items_count, method, created_at)
		values ($1, 10000, 6000, 4000, 2, 'cash', $2)`, o1, start.Add(12*time.Hour))
	// 2. 纯扫码单：5000
	o2 := newPOSOrder(t, pool, "bar-2")
	execSQL(t, pool, `insert into payments (order_id, amount_cents, balance_paid_cents, external_paid_cents, items_count, method, created_at)
		values ($1, 5000, 0, 5000, 1, 'qr', $2)`, o2, start.Add(13*time.Hour))
	// 3. 纯储值单：3000（external_paid_cents = 0，不进外部渠道明细）
	o3 := newPOSOrder(t, pool, "bar-3")
	execSQL(t, pool, `insert into payments (order_id, amount_cents, balance_paid_cents, external_paid_cents, items_count, method, created_at)
		values ($1, 3000, 3000, 0, 1, 'balance', $2)`, o3, start.Add(14*time.Hour))
	// 4. 已退款刷卡单：8800（refunded_at 非空，必须全部排除）
	o4 := newPOSOrder(t, pool, "table-1")
	execSQL(t, pool, `insert into payments (order_id, amount_cents, balance_paid_cents, external_paid_cents, items_count, method, refunded_cents, refunded_at, created_at)
		values ($1, 8800, 0, 8800, 1, 'card', 8800, $2, $2)`, o4, start.Add(15*time.Hour))

	tx := beginTestTx(t, pool)
	posIn, err := LoadPOSInsights(ctx, tx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if posIn.Received != 18000 || posIn.ExternalReceivedCents != 9000 || posIn.BalancePaidCents != 9000 ||
		posIn.Orders != 3 || posIn.Payments != 3 {
		t.Fatalf("POSInsights 汇总不对: %+v", posIn)
	}
	if len(posIn.MethodBreakdown) != 2 ||
		posIn.MethodBreakdown[0].Method != "qr" || posIn.MethodBreakdown[0].AmountCents != 5000 || posIn.MethodBreakdown[0].Label != "扫码" ||
		posIn.MethodBreakdown[1].Method != "cash" || posIn.MethodBreakdown[1].AmountCents != 4000 || posIn.MethodBreakdown[1].Label != "现金" {
		t.Fatalf("MethodBreakdown 外部渠道拆分不对（混合支付不得串账）: %+v", posIn.MethodBreakdown)
	}

	// 验证 Dashboard 合并 paymentsPeriodSummary 路径与独立调用结果完全一致
	paySum, err := loadPaymentsPeriodSummary(ctx, tx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	posMerged, err := loadPOSInsightsWithSummary(ctx, tx, start, end, paySum)
	if err != nil {
		t.Fatal(err)
	}
	loyStandalone, err := LoadLoyaltyInsights(ctx, tx, start, end, end)
	if err != nil {
		t.Fatal(err)
	}
	loyMerged, err := loadLoyaltyInsightsWithSummary(ctx, tx, start, end, end, paySum)
	if err != nil {
		t.Fatal(err)
	}
	if posMerged.Received != posIn.Received || posMerged.ExternalReceivedCents != posIn.ExternalReceivedCents ||
		loyMerged.ExternalReceivedCents != loyStandalone.ExternalReceivedCents ||
		loyMerged.BalanceConsumedCents != loyStandalone.BalanceConsumedCents {
		t.Fatalf("合并扫描路径与独立加载不一致: pos=%+v/%+v loy=%+v/%+v", posMerged, posIn, loyMerged, loyStandalone)
	}
}

// TestListLedgerEventsCursorFourStaticBranches 验证 4 组静态 SQL 分支、跨 Generic Plan 阈值重复调用以及新操作类型标签。
func TestListLedgerEventsCursorFourStaticBranches(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()

	// 先静态断言 4 组分支 SQL 均不含 ($1 = '' OR ...) 动态空判，防止 pgx Generic Plan 击穿索引
	now := time.Now().UTC()
	for _, tc := range []struct {
		name     string
		kind     string
		beforeAt *time.Time
		wantArgs int
	}{
		{"all-first", "", nil, 1},
		{"all-next", "", &now, 3},
		{"kind-first", platform.OpPaymentRefund, nil, 2},
		{"kind-next", platform.OpPaymentRefund, &now, 4},
	} {
		q, args := ledgerEventsCursorQuery(tc.kind, tc.beforeAt, 100)
		if len(args) != tc.wantArgs {
			t.Fatalf("%s args len = %d, want %d", tc.name, len(args), tc.wantArgs)
		}
		if strings.Contains(q, "is null or") || strings.Contains(q, "= '' or") {
			t.Fatalf("%s SQL 不应包含动态 OR 空判: %s", tc.name, q)
		}
	}

	if !validOperationKind(platform.OpPaymentRefund) || RecordKindLabel(platform.OpPaymentRefund) != "退单退款" {
		t.Fatalf("OpPaymentRefund 未注册到 RecordKinds: valid=%v label=%q",
			validOperationKind(platform.OpPaymentRefund), RecordKindLabel(platform.OpPaymentRefund))
	}
	if !validOperationKind(platform.OpKegAdjust) || RecordKindLabel(platform.OpKegAdjust) != "酒桶成本调整" {
		t.Fatalf("OpKegAdjust 未注册到 RecordKinds: valid=%v label=%q",
			validOperationKind(platform.OpKegAdjust), RecordKindLabel(platform.OpKegAdjust))
	}

	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	for i := range 60 {
		kind := platform.OpPaymentRefund
		if i%2 == 1 {
			kind = platform.OpKegAdjust
		}
		execSQL(t, pool, `insert into operation_events (occurred_at, kind, subject, detail, actor)
			values ($1, $2, $3, 'detail', 'boss')`, base.Add(time.Duration(i)*time.Second), kind, "subj")
	}

	// 连续跑 8 次覆盖 pgx 第 6 次 Generic Plan 切换
	for range 8 {
		all1, hasNext1, err := ListLedgerEventsCursor(ctx, pool, "", nil, 0)
		if err != nil || len(all1) != recordPageSize || !hasNext1 {
			t.Fatalf("branch1 len=%d hasNext=%v err=%v", len(all1), hasNext1, err)
		}
		last1 := all1[len(all1)-1]
		all2, hasNext2, err := ListLedgerEventsCursor(ctx, pool, "", &last1.OccurredAt, last1.ID)
		if err != nil || len(all2) != 10 || hasNext2 {
			t.Fatalf("branch2 len=%d hasNext=%v err=%v", len(all2), hasNext2, err)
		}

		ref1, refNext1, err := ListLedgerEventsCursor(ctx, pool, platform.OpPaymentRefund, nil, 0)
		if err != nil || len(ref1) != 30 || refNext1 {
			t.Fatalf("branch3 len=%d hasNext=%v err=%v", len(ref1), refNext1, err)
		}
		mid := ref1[9]
		ref2, refNext2, err := ListLedgerEventsCursor(ctx, pool, platform.OpPaymentRefund, &mid.OccurredAt, mid.ID)
		if err != nil || len(ref2) != 20 || refNext2 {
			t.Fatalf("branch4 len=%d hasNext=%v err=%v", len(ref2), refNext2, err)
		}
		for _, ev := range ref2 {
			if ev.Kind != platform.OpPaymentRefund {
				t.Fatalf("branch4 混入其他类型流水: %+v", ev)
			}
		}
	}
}

// TestCampaignRefundedBalanceAndRetailSnapshotCost 验证：
//  1. 储值消费退款后，StoredValue、SalesInsights.BonusDiscountCents 与 LoyaltyInsights.BalanceAdjustCents 全部净归零不串账；
//  2. retail_sales.payment_id 已关联时，Discounts.CostCents 读取冻结零售成本快照，不受事后修改 retail_items.cost_cents 影响。
func TestCampaignRefundedBalanceAndRetailSnapshotCost(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), ui.RoleBoss)

	retailID := seedRetail(t, pool, 4000, 1500, 10)
	memberID, err := loyalty.QuickCreateMember(ctx, pool, "退款对账会员", "13900008888")
	if err != nil {
		t.Fatal(err)
	}
	// 实充 10000 + 赠金 2500（20% 赠金）
	if _, err := loyalty.RechargeMember(ctx, pool, memberID, 10000, 2500, "qr", "首充", "ref-bal-rc-1"); err != nil {
		t.Fatal(err)
	}
	ruleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "快照测试9折", Kind: "percent", DiscountBPS: 9000, Scope: "all", AllowStaff: true, Active: true, SortOrder: 60,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 单1：现金买零售 4000 -> 9折 3600，将 retail_sales.payment_id 绑定后事后篡改 retail_items.cost_cents=9999，验证快照成本保持 1500
	ord1, _ := pos.EnsureOrder(ctx, pool, "bar-1")
	_ = pos.AddRetailOrderItem(ctx, pool, ord1, retailID)
	res1, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ord1, unpaidIDs(t, pool, ord1), pos.PayOptions{
		DiscountRuleID: &ruleID, Method: "cash", IdempotencyKey: "snap-pay-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update retail_sales set payment_id=$1 where id=(select max(id) from retail_sales)`, res1.PaymentID)
	execSQL(t, pool, `update retail_items set cost_cents=9999 where id=$1`, retailID)

	// 单2：储值付 4000（本金 3200 + 赠金 800）随后整单冲正（payments.refunded_at + retail_sales.voided_at + 退回余额）
	ord2, _ := pos.EnsureOrder(ctx, pool, "bar-2")
	_ = pos.AddRetailOrderItem(ctx, pool, ord2, retailID)
	res2, err := pos.PayItemsWithOptions(ctx, pool, pos.ManualGateway{}, ord2, unpaidIDs(t, pool, ord2), pos.PayOptions{
		MemberID: &memberID, Method: "balance", IdempotencyKey: "ref-bal-pay-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update retail_sales set payment_id=$1, voided_at=now() where id=(select max(id) from retail_sales)`, res2.PaymentID)
	execSQL(t, pool, `update payments set refunded_cents=amount_cents, refunded_at=now() where id=$1`, res2.PaymentID)
	txRev, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.ReverseCheckoutLoyaltyTx(ctx, txRev, loyalty.CheckoutReverseParams{
		PaymentID:        res2.PaymentID,
		OrderID:          ord2,
		MemberID:         memberID,
		AmountCents:      res2.AmountCents,
		BalancePaidCents: res2.BalancePaidCents,
		PointsEarned:     res2.PointsEarned,
		PointsSpent:      res2.PointsSpent,
		Note:             "退单冲正",
	}); err != nil {
		t.Fatalf("冲正会员账本失败: %v", err)
	}
	if err := txRev.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	start := platform.BusinessDayStart(now)
	end := start.AddDate(0, 0, 1)
	tx := beginTestTx(t, pool)

	ci, err := LoadCampaignInsights(ctx, tx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(ci.Discounts) != 1 || ci.Discounts[0].CostCents != 1500 || ci.Discounts[0].NetRevenueCents != 3600 || ci.Discounts[0].NetProfitCents != 2100 {
		t.Fatalf("Discounts 应使用 retail_sales 冻结成本 1500 而非事后改价 9999: %+v", ci.Discounts)
	}
	if ci.StoredValue.PrincipalConsumedCents != 0 || ci.StoredValue.BonusConsumedCents != 0 ||
		ci.StoredValue.CurrentPrincipalLiabilityCents != 10000 || ci.StoredValue.CurrentBonusBalanceCents != 2500 {
		t.Fatalf("退款后储值消耗应归零且余额全额恢复: %+v", ci.StoredValue)
	}

	sales, err := LoadSalesInsights(ctx, tx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if sales.BonusDiscountCents != 0 || sales.Retail.Revenue != 3600 || sales.Current.Revenue != 3600 {
		t.Fatalf("退款后 Sales 赠金折让与零售营收不对: %+v", sales)
	}

	li, err := LoadLoyaltyInsights(ctx, tx, start, end, now)
	if err != nil {
		t.Fatal(err)
	}
	if li.BalanceConsumedCents != 0 || li.BonusDiscountCents != 0 || li.BalanceAdjustCents != 0 || li.TotalBalanceLiability != 12500 {
		t.Fatalf("退款后 LoyaltyInsights 储值与调账应归零不串账: %+v", li)
	}
}
