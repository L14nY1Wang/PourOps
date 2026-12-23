package pos

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"pourops/internal/event"
	"pourops/internal/loyalty"
	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/testutil"
	"pourops/internal/ui"
	"pourops/migrations"
	"pourops/web"
)

func TestPosLoyaltyDiscountsPermissionsAndReconciliation(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	staffCtx := platform.WithActorRole(platform.WithActor(context.Background(), "staff1"), ui.RoleStaff)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	keg := seedKeg(t, pool, 5800)
	retail := seedRetail(t, pool, 3000, 1000, 10)
	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "测试会员", "13800001111")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberID, 20000, 2000, "qr", "测试充值", "rc-test-1"); err != nil {
		t.Fatal(err)
	}
	plans, err := loyalty.ListPassPlans(mgrCtx, pool, true)
	if err != nil || len(plans) == 0 {
		t.Fatal(err)
	}
	if _, err := loyalty.IssuePass(mgrCtx, pool, memberID, plans[0].ID, "cash", "买月卡", "ps-test-1"); err != nil {
		t.Fatal(err)
	}

	// 找到 85 折（仅店长/BOSS）规则
	var restrictedRuleID int64
	if err := pool.QueryRow(mgrCtx, `select id from discount_rules where allow_staff = false and kind='percent' limit 1`).Scan(&restrictedRuleID); err != nil {
		t.Fatal(err)
	}

	orderID, err := EnsureOrder(staffCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := BindOrderMember(staffCtx, pool, orderID, memberID); err != nil {
		t.Fatal(err)
	}
	if err := AddOrderItem(staffCtx, pool, orderID, "beer", keg, "测试酒厂 · 测试IPA", 5800, 330); err != nil {
		t.Fatal(err)
	}
	if err := AddOrderItem(staffCtx, pool, orderID, "retail", retail, "薯片 原味", 3000, 0); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, orderID)

	// 1. 店员越权选 85 折或自定义折扣必须被后端拒绝
	if _, err := PayItemsWithOptions(staffCtx, pool, ManualGateway{}, orderID, ids, PayOptions{
		DiscountRuleID: &restrictedRuleID,
	}); err == nil {
		t.Fatal("店员不应能用受限 85 折结账")
	}
	if _, err := PayItemsWithOptions(staffCtx, pool, ManualGateway{}, orderID, ids, PayOptions{
		CustomDiscount: &loyalty.CustomDiscount{Kind: "fixed", FixedCents: 500, Scope: "all"},
	}); err == nil {
		t.Fatal("店员不应能用自定义立减结账")
	}

	// 2. 用 HTTP 服务测店员请求被拒、以及店长用月卡+储值结账成功
	renderer := ui.MustRenderer(web.TemplatesFS, nil, func() string { return "PourOps" })
	svc := NewService(pool, renderer, nil, ManualGateway{}, NoopPrinter{})
	svc.SetSettingsStore(settings.NewSettingsStore(pool, "PourOps"))

	form := url.Values{
		"items":                 {strconv.FormatInt(ids[0], 10), strconv.FormatInt(ids[1], 10)},
		"member_id":             {strconv.FormatInt(memberID, 10)},
		"custom_discount_kind":  {"fixed"},
		"custom_discount_value": {"5"},
	}
	reqStaff := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode())).WithContext(staffCtx)
	reqStaff.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqStaff.SetPathValue("id", strconv.FormatInt(orderID, 10))
	recStaff := httptest.NewRecorder()
	svc.PosPreviewPay(recStaff, reqStaff)
	if recStaff.Code != http.StatusBadRequest {
		t.Fatalf("店员请求自定义折扣预览应返回 400，实际 %d body=%s", recStaff.Code, recStaff.Body.String())
	}

	// 店长使用月卡免 1 杯（5800）+ 储值付剩余（3000），营业额应收 3000，让利 5800
	res, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, orderID, ids, PayOptions{
		MemberID:       &memberID,
		UsePass:        true,
		Method:         "balance",
		IdempotencyKey: "pay-loyalty-1",
	})
	if err != nil {
		t.Fatalf("店长结账失败: %v", err)
	}
	if res.GrossCents != 8800 || res.PassDiscountCents != 5800 || res.AmountCents != 3000 ||
		res.BalancePaidCents != 3000 || res.ExternalPaidCents != 0 || res.PassCupsUsed != 1 {
		t.Fatalf("结账结果不对: %+v", res)
	}

	// 校验酒水与零售账目分摊对账
	if got := qInt(t, pool, `select amount_cents from keg_pours where payment_id=$1`, res.PaymentID); got != 0 {
		t.Fatalf("月卡免单的那杯啤酒 keg_pours.amount_cents 应为 0，实际 %d", got)
	}
	if got := qInt(t, pool, `select total_cents from retail_sales`); got != 3000 {
		t.Fatalf("零售实收应为 3000，实际 %d", got)
	}
}

func TestConcurrentBalanceAndPassDailyQuota(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), ui.RoleBoss)

	keg := seedKeg(t, pool, 4000)
	memberID, err := loyalty.QuickCreateMember(ctx, pool, "并发会员", "13700002222")
	if err != nil {
		t.Fatal(err)
	}
	// 余额仅够付 1 单（5000 分，每单 4000 分）
	if _, err := loyalty.RechargeMember(ctx, pool, memberID, 5000, 0, "qr", "充值", "rc-conc"); err != nil {
		t.Fatal(err)
	}
	plans, err := loyalty.ListPassPlans(ctx, pool, true)
	if err != nil || len(plans) == 0 {
		t.Fatal(err)
	}
	if _, err := loyalty.IssuePass(ctx, pool, memberID, plans[0].ID, "qr", "办卡", "ps-conc"); err != nil {
		t.Fatal(err)
	}

	// A. 4 个台位同时用同一张月卡（每日限 1 杯）+ ExpectedTotalCents=0 核销，严格只有 1 单能免单成功
	passSpots := []string{"bar-1", "bar-2", "bar-3", "table-1"}
	passOrders := make([]int64, len(passSpots))
	passIDs := make([][]int64, len(passSpots))
	for i, sp := range passSpots {
		oid, err := EnsureOrder(ctx, pool, sp)
		if err != nil {
			t.Fatal(err)
		}
		if err := AddOrderItem(ctx, pool, oid, "beer", keg, "测试IPA", 4000, 330); err != nil {
			t.Fatal(err)
		}
		passOrders[i] = oid
		passIDs[i] = unpaidIDs(t, pool, oid)
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(passSpots))
	zero := 0
	for i := range passSpots {
		wg.Add(1)
		go func(oid int64, ids []int64) {
			defer wg.Done()
			_, err := PayItemsWithOptions(ctx, pool, ManualGateway{}, oid, ids, PayOptions{
				MemberID:           &memberID,
				UsePass:            true,
				ExpectedTotalCents: &zero,
			})
			errs <- err
		}(passOrders[i], passIDs[i])
	}
	wg.Wait()
	close(errs)
	passOK := 0
	for err := range errs {
		if err == nil {
			passOK++
		}
	}
	if passOK != 1 {
		t.Fatalf("每日限1杯月卡并发核销只能成功 1 单，实际 %d", passOK)
	}
	if got := qInt(t, pool, `select coalesce(sum(cups),0)::int from member_pass_usages where member_id=$1`, memberID); got != 1 {
		t.Fatalf("月卡核销记录应严格为 1 杯，实际 %d", got)
	}

	// B. 3 个台位同时扣同一会员 5000 分储值余额（每单 4000 分），严格只有 1 单能成功且余额不能变负
	balSpots := []string{"table-2", "table-3", "table-4"}
	balOrders := make([]int64, len(balSpots))
	balIDs := make([][]int64, len(balSpots))
	for i, sp := range balSpots {
		oid, err := EnsureOrder(ctx, pool, sp)
		if err != nil {
			t.Fatal(err)
		}
		if err := AddOrderItem(ctx, pool, oid, "beer", keg, "测试IPA", 4000, 330); err != nil {
			t.Fatal(err)
		}
		balOrders[i] = oid
		balIDs[i] = unpaidIDs(t, pool, oid)
	}

	var wg2 sync.WaitGroup
	errs2 := make(chan error, len(balSpots))
	for i := range balSpots {
		wg2.Add(1)
		go func(oid int64, ids []int64) {
			defer wg2.Done()
			_, err := PayItemsWithOptions(ctx, pool, ManualGateway{}, oid, ids, PayOptions{
				MemberID: &memberID,
				Method:   "balance",
			})
			errs2 <- err
		}(balOrders[i], balIDs[i])
	}
	wg2.Wait()
	close(errs2)
	balOK := 0
	for err := range errs2 {
		if err == nil {
			balOK++
		}
	}
	if balOK != 1 {
		t.Fatalf("余额 5000 并发付 4000 只能成功 1 单，实际 %d", balOK)
	}
	if got := qInt(t, pool, `select balance_cents from members where id=$1`, memberID); got != 1000 {
		t.Fatalf("余额应严格剩 1000，实际 %d", got)
	}
}

func TestLoyaltyCheckoutRollbackOnGatewayFailure(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), ui.RoleBoss)

	keg := seedKeg(t, pool, 4000)
	memberID, err := loyalty.QuickCreateMember(ctx, pool, "回滚会员", "13600003333")
	if err != nil {
		t.Fatal(err)
	}
	// 储值 2000 + 月卡免 1 杯(4000) + 外部扫码补差 2000 > 0，确保触发外部网关并验证网关失败时余额与月卡全部回滚
	if _, err := loyalty.RechargeMember(ctx, pool, memberID, 2000, 0, "qr", "充值", "rc-rb"); err != nil {
		t.Fatal(err)
	}
	plans, _ := loyalty.ListPassPlans(ctx, pool, true)
	if _, err := loyalty.IssuePass(ctx, pool, memberID, plans[0].ID, "cash", "开卡", "ps-rb"); err != nil {
		t.Fatal(err)
	}

	oid, _ := EnsureOrder(ctx, pool, "bar-1")
	_ = AddOrderItem(ctx, pool, oid, "beer", keg, "测试IPA", 4000, 330)
	_ = AddOrderItem(ctx, pool, oid, "beer", keg, "测试IPA", 4000, 330)
	ids := unpaidIDs(t, pool, oid)

	if _, err := PayItemsWithOptions(ctx, pool, stubGateway{err: platform.UserErr("网关拒绝")}, oid, ids, PayOptions{
		MemberID:   &memberID,
		UsePass:    true,
		UseBalance: true,
		Method:     "qr",
	}); err == nil {
		t.Fatal("网关报错应回滚整笔交易")
	}

	if got := qInt(t, pool, `select balance_cents from members where id=$1`, memberID); got != 2000 {
		t.Fatalf("回滚后余额应保持 2000，实际 %d", got)
	}
	if got := qInt(t, pool, `select count(*)::int from member_pass_usages where member_id=$1`, memberID); got != 0 {
		t.Fatalf("回滚后不应记录月卡核销: %d", got)
	}
	if got := qInt(t, pool, `select used_total from member_passes where member_id=$1`, memberID); got != 0 {
		t.Fatalf("回滚后月卡 used_total 应保持 0，实际 %d", got)
	}
}

func TestPosFreeFlowUpfrontPourAndEndLifecycle(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	staffCtx := platform.WithActorRole(platform.WithActor(context.Background(), "staff1"), ui.RoleStaff)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	seedTapKeg := func(no, name string, price330, costCents int) int64 {
		var beerID, kegID int64
		if err := pool.QueryRow(mgrCtx, `insert into beers (no, brewery, name, price_330, on_screen)
			values ($1, '测试厂牌', $2, $3, true) returning id`, no, name, price330).Scan(&beerID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(mgrCtx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
			values ($1, 20000, $2, now(), now()) returning id`, beerID, costCents).Scan(&kegID); err != nil {
			t.Fatal(err)
		}
		return kegID
	}
	kegAllowed := seedTapKeg("1", "基础拉格", 4000, 20000)
	kegExcludedTap := seedTapKeg("8", "高价帝国世涛", 6000, 40000)
	retailID := seedRetail(t, pool, 2500, 1000, 5)

	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "畅饮会员", "13900004444")
	if err != nil {
		t.Fatal(err)
	}

	staffRuleID, err := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name:         "单人常规畅饮",
		Kind:         "free_flow",
		FixedCents:   12800,
		AllowedTaps:  "1-4",
		MaxUnitCents: 4500,
		AllowStaff:   true,
		Active:       true,
		SortOrder:    65,
	})
	if err != nil {
		t.Fatalf("SaveDiscountRule staffRule failed: %v", err)
	}
	restrictedRuleID, err := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name:         "VIP畅饮专场",
		Kind:         "free_flow",
		FixedCents:   16800,
		AllowedTaps:  "1-4",
		MaxUnitCents: 4500,
		AllowStaff:   false,
		Active:       true,
		SortOrder:    70,
	})
	if err != nil {
		t.Fatalf("SaveDiscountRule restricted failed: %v", err)
	}

	orderID, err := EnsureOrder(staffCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := BindOrderMember(staffCtx, pool, orderID, memberID); err != nil {
		t.Fatal(err)
	}
	// 先喝后转畅饮：开通前已先点 1 杯 1 号桶拉格（不需要额外权限，但开通流水会详细登记）
	if err := AddBeerOrderItem(staffCtx, pool, orderID, kegAllowed, 330); err != nil {
		t.Fatal(err)
	}

	// 1. 受限规则仍禁止店员开通；允许店员的规则可直接开通（含先喝后转畅饮），单人收费 12800，订单保持开启
	if _, err := StartOrderFreeFlow(staffCtx, pool, ManualGateway{}, orderID, restrictedRuleID, FreeFlowStartOptions{
		Method: "cash", IdempotencyKey: "ff-st-deny", ActorRole: ui.RoleStaff,
	}); err == nil {
		t.Fatal("受限畅饮规则应拒绝店员开通")
	}
	startRes, err := StartOrderFreeFlow(staffCtx, pool, ManualGateway{}, orderID, staffRuleID, FreeFlowStartOptions{
		Method: "cash", Note: "先喝后转", IdempotencyKey: "ff-st-1", ActorRole: ui.RoleStaff,
	})
	if err != nil {
		t.Fatalf("StartOrderFreeFlow failed: %v", err)
	}
	if startRes.AmountCents != 12800 || startRes.Closed || startRes.Replayed ||
		startRes.MemberID == nil || *startRes.MemberID != memberID || startRes.PointsEarned != 128 {
		t.Fatalf("StartOrderFreeFlow unexpected: %+v", startRes)
	}
	// 畅饮券购买本身计入会员累计消费与累计订单(+1)及积分
	var spentAfterStart int64
	var ordersAfterStart, pointsAfterStart int
	if err := pool.QueryRow(mgrCtx, `select lifetime_spent_cents, lifetime_orders, points from members where id=$1`, memberID).
		Scan(&spentAfterStart, &ordersAfterStart, &pointsAfterStart); err != nil {
		t.Fatal(err)
	}
	if spentAfterStart != 12800 || ordersAfterStart != 1 || pointsAfterStart != 128 {
		t.Fatalf("开通畅饮后会员消费/订单/积分不对: spent=%d orders=%d pts=%d", spentAfterStart, ordersAfterStart, pointsAfterStart)
	}

	// 幂等重放与防重复开通校验
	replayRes, err := StartOrderFreeFlow(staffCtx, pool, ManualGateway{}, orderID, staffRuleID, FreeFlowStartOptions{
		Method: "cash", Note: "先喝后转", IdempotencyKey: "ff-st-1", ActorRole: ui.RoleStaff,
	})
	if err != nil || !replayRes.Replayed || replayRes.PaymentID != startRes.PaymentID {
		t.Fatalf("StartOrderFreeFlow replay = %+v err=%v", replayRes, err)
	}
	if _, err := StartOrderFreeFlow(mgrCtx, pool, ManualGateway{}, orderID, staffRuleID, FreeFlowStartOptions{
		Method: "cash", IdempotencyKey: "ff-st-dup", ActorRole: ui.RoleManager,
	}); err == nil {
		t.Fatal("同一台位不应重复开通第二个畅饮会话")
	}

	spots, err := ListSpots(mgrCtx, pool)
	if err != nil || !spots[0].Busy() || !spots[0].FreeFlowActive {
		t.Fatalf("bar-1 spot should reflect active FreeFlow: %+v err=%v", spots, err)
	}

	// 2. 第一轮记账活动内酒品（开通前 1 杯 + 开通后再点 1 杯 = 2 杯）：记账 ¥0、扣桶容成本，会员订单数与消费不重复增长
	if err := AddBeerOrderItem(staffCtx, pool, orderID, kegAllowed, 330); err != nil {
		t.Fatal(err)
	}
	ids1 := unpaidIDs(t, pool, orderID)
	pourRes, err := PayItemsWithOptions(staffCtx, pool, ManualGateway{}, orderID, ids1, PayOptions{
		IdempotencyKey: "ff-pour-1",
	})
	if err != nil {
		t.Fatalf("畅饮酒品记账失败: %v", err)
	}
	if pourRes.AmountCents != 0 || pourRes.FreeFlowCups != 2 || pourRes.FreeFlowDiscountCents != 8000 ||
		pourRes.Method != "free_flow" || pourRes.Closed {
		t.Fatalf("pourRes unexpected: %+v", pourRes)
	}
	if got := qInt(t, pool, `select coalesce(sum(ml),0)::int from keg_pours where keg_id=$1`, kegAllowed); got != 660 {
		t.Fatalf("keg_pours ml = %d, want 660", got)
	}
	if got := qInt(t, pool, `select coalesce(sum(cost_cents),0)::int from keg_pours where keg_id=$1`, kegAllowed); got != 660 {
		t.Fatalf("keg_pours cost_cents = %d, want 660", got)
	}
	// M4/L2：¥0 出酒记账不增加会员累计订单、消费额或积分
	var spentAfterPour int64
	var ordersAfterPour, pointsAfterPour int
	if err := pool.QueryRow(mgrCtx, `select lifetime_spent_cents, lifetime_orders, points from members where id=$1`, memberID).
		Scan(&spentAfterPour, &ordersAfterPour, &pointsAfterPour); err != nil {
		t.Fatal(err)
	}
	if spentAfterPour != 12800 || ordersAfterPour != 1 || pointsAfterPour != 128 {
		t.Fatalf("0元畅饮出酒不应增加消费/订单/积分: spent=%d orders=%d pts=%d", spentAfterPour, ordersAfterPour, pointsAfterPour)
	}

	// 减掉未付商品最后一行时，只要畅饮还在进行中绝不能自动关单
	if err := AddRetailOrderItem(staffCtx, pool, orderID, retailID); err != nil {
		t.Fatal(err)
	}
	tmpIDs := unpaidIDs(t, pool, orderID)
	if err := LessOrderItem(staffCtx, pool, orderID, tmpIDs[0]); err != nil {
		t.Fatal(err)
	}
	ovMid, err := LoadOrder(staffCtx, pool, orderID)
	if err != nil || ovMid.Closed {
		t.Fatalf("畅饮生效中删空未付行不应关单: ov=%+v err=%v", ovMid, err)
	}

	// 3. 第二轮点超范围 8 号酒头 + 零售零食单独付款（8500）；仅这 8500 计入会员消费与积分
	if err := AddBeerOrderItem(staffCtx, pool, orderID, kegExcludedTap, 330); err != nil {
		t.Fatal(err)
	}
	if err := AddRetailOrderItem(staffCtx, pool, orderID, retailID); err != nil {
		t.Fatal(err)
	}
	if _, err := EndOrderFreeFlow(staffCtx, pool, orderID); err == nil {
		t.Fatal("篮子里有未结商品时不应允许直接结束畅饮")
	}

	ids2 := unpaidIDs(t, pool, orderID)
	extraRes, err := PayItemsWithOptions(staffCtx, pool, ManualGateway{}, orderID, ids2, PayOptions{
		Method:         "qr",
		IdempotencyKey: "ff-extra-1",
	})
	if err != nil {
		t.Fatalf("活动外酒水零食结账失败: %v", err)
	}
	if extraRes.AmountCents != 8500 || extraRes.FreeFlowCups != 0 || extraRes.Closed || extraRes.PointsEarned != 85 {
		t.Fatalf("extraRes unexpected: %+v", extraRes)
	}
	var spentAfterExtra int64
	var ordersAfterExtra, pointsAfterExtra int
	if err := pool.QueryRow(mgrCtx, `select lifetime_spent_cents, lifetime_orders, points from members where id=$1`, memberID).
		Scan(&spentAfterExtra, &ordersAfterExtra, &pointsAfterExtra); err != nil {
		t.Fatal(err)
	}
	if spentAfterExtra != 21300 || ordersAfterExtra != 1 || pointsAfterExtra != 213 {
		t.Fatalf("单独付款后会员累计消费/订单/积分不对: spent=%d orders=%d pts=%d", spentAfterExtra, ordersAfterExtra, pointsAfterExtra)
	}

	// 4. 离店清台：结束畅饮并关闭订单；校验开通/出酒/结束三条详细营运流水均落账
	endedFF, err := EndOrderFreeFlow(staffCtx, pool, orderID)
	if err != nil {
		t.Fatalf("EndOrderFreeFlow failed: %v", err)
	}
	if endedFF.Headcount != 1 || endedFF.TotalPaidCents != 12800 || endedFF.RecordedCups != 2 || endedFF.RecordedML != 660 {
		t.Fatalf("endedFF summary mismatch: %+v", endedFF)
	}
	ov, err := LoadOrder(staffCtx, pool, orderID)
	if err != nil || !ov.Closed || ov.FreeFlow != nil {
		t.Fatalf("结束畅饮后订单应关闭且无 active free-flow: ov=%+v err=%v", ov, err)
	}
	var startLogs, pourLogs, endLogs int
	_ = pool.QueryRow(mgrCtx, `select count(*) filter (where kind=$1 and detail like '%先喝后转畅饮%'),
		count(*) filter (where kind=$2 and detail like '%出酒 2 杯%'),
		count(*) filter (where kind=$3 and detail like '%累计出酒 2 杯%')
		from operation_events`, platform.OpFreeFlowStart, platform.OpFreeFlowPour, platform.OpFreeFlowEnd).
		Scan(&startLogs, &pourLogs, &endLogs)
	if startLogs != 1 || pourLogs != 1 || endLogs != 1 {
		t.Fatalf("畅饮详细营运流水条数不对: start=%d pour=%d end=%d", startLogs, pourLogs, endLogs)
	}
}

func TestFreeFlowBusinessDayExpiry07CutoffAndConcurrency(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	var beerID, kegID int64
	if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('1', '测试酒厂', '拉格', 4000, true) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 20000, now(), now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	ruleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "单日畅饮", Kind: "free_flow", FixedCents: 10000, AllowStaff: true, Active: true, SortOrder: 10,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 并发两次 StartOrderFreeFlow：严格只有 1 次成功，另一个返回友好冲突错误
	raceOrderID, err := EnsureOrder(ctx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, e := StartOrderFreeFlow(ctx, pool, ManualGateway{}, raceOrderID, ruleID, FreeFlowStartOptions{
				Method:         "cash",
				IdempotencyKey: "race-ff-" + strconv.Itoa(idx),
				ActorRole:      ui.RoleManager,
			})
			errs <- e
		}(i)
	}
	wg.Wait()
	close(errs)
	okCnt, failCnt := 0, 0
	for e := range errs {
		if e == nil {
			okCnt++
		} else {
			failCnt++
		}
	}
	if okCnt != 1 || failCnt != 1 {
		t.Fatalf("并发开通同一台畅饮应 1 成功 1 拒绝，实际 ok=%d fail=%d", okCnt, failCnt)
	}

	// 验证次日 07:00 过期：将 expires_at 回拨到 1 分钟前
	if _, err := pool.Exec(ctx, `update order_free_flows set started_at = now() - interval '25 hours', expires_at = now() - interval '1 minute' where order_id=$1`, raceOrderID); err != nil {
		t.Fatal(err)
	}
	spots, err := ListSpots(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if spots[0].FreeFlowActive {
		t.Fatalf("已过 07:00 的畅饮不应再显示为生效中: %+v", spots[0])
	}
	if err := AddBeerOrderItem(ctx, pool, raceOrderID, kegID, 330); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, raceOrderID)
	prev, _, err := PreviewCheckout(ctx, pool, raceOrderID, ids, PayOptions{})
	if err != nil || prev.AmountCents != 4000 || prev.FreeFlowCups != 0 {
		t.Fatalf("过期畅饮预览应恢复原价 4000: prev=%+v err=%v", prev, err)
	}
	payRes, err := PayItemsWithOptions(ctx, pool, ManualGateway{}, raceOrderID, ids, PayOptions{Method: "qr"})
	if err != nil || payRes.AmountCents != 4000 || !payRes.Closed {
		t.Fatalf("过期畅饮结账应按原价 4000 收款并关单: res=%+v err=%v", payRes, err)
	}
	var st string
	if err := pool.QueryRow(ctx, `select status from order_free_flows where order_id=$1`, raceOrderID).Scan(&st); err != nil || st != "ended" {
		t.Fatalf("过期畅饮在结账后应自动标为 ended，实际 status=%q err=%v", st, err)
	}
}

func TestReviewRegressionStalePassFullBalanceMaskingAndCaps(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	staffCtx := platform.WithActorRole(platform.WithActor(context.Background(), "staff1"), ui.RoleStaff)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	keg := seedKeg(t, pool, 4000)
	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "脱敏回归测试", "13812348000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberID, 10000, 0, "qr", "充值", "rc-reg-1"); err != nil {
		t.Fatal(err)
	}
	plans, _ := loyalty.ListPassPlans(mgrCtx, pool, true)
	passRes, err := loyalty.IssuePass(mgrCtx, pool, memberID, plans[0].ID, "cash", "发卡", "ps-reg-1")
	if err != nil {
		t.Fatal(err)
	}
	stalePassID := passRes.Pass.ID
	if err := loyalty.RevokePass(mgrCtx, pool, memberID, stalePassID, "测试作废"); err != nil {
		t.Fatal(err)
	}

	orderID, err := EnsureOrder(staffCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := BindOrderMember(staffCtx, pool, orderID, memberID); err != nil {
		t.Fatal(err)
	}
	if err := AddOrderItem(staffCtx, pool, orderID, "beer", keg, "IPA", 4000, 330); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, orderID)

	// M1: 作废月卡后页面仍带着 stale pass_id，只要 UsePass=false 就必须允许预览和结账
	prev, _, err := PreviewCheckout(staffCtx, pool, orderID, ids, PayOptions{
		MemberID:     &memberID,
		MemberPassID: &stalePassID,
		UsePass:      false,
		UseBalance:   true,
		Method:       "qr",
	})
	if err != nil || prev.AmountCents != 4000 || prev.BalancePaidCents != 4000 || prev.ExternalPaidCents != 0 {
		t.Fatalf("作废月卡且未勾选月卡时预览不应失败: prev=%+v err=%v", prev, err)
	}

	// M2: Method="qr" + UseBalance=true 且余额全额覆盖 -> payments.method 自动记为 balance
	payRes, err := PayItemsWithOptions(staffCtx, pool, ManualGateway{}, orderID, ids, PayOptions{
		MemberID:       &memberID,
		MemberPassID:   &stalePassID,
		UsePass:        false,
		UseBalance:     true,
		Method:         "qr",
		IdempotencyKey: "reg-bal-1",
	})
	if err != nil {
		t.Fatalf("结账失败: %v", err)
	}
	if payRes.Method != "balance" || payRes.BalancePaidCents != 4000 || payRes.ExternalPaidCents != 0 {
		t.Fatalf("全额储值抵扣应修正 method=balance: %+v", payRes)
	}

	// M5 + L5: 短关键词 / 通配符禁止枚举；店员搜到脱敏手机号、店长看明文；事件主题不带完整手机号
	for _, q := range []string{"", "138", "%", "___", "张"} {
		res, serr := loyalty.SearchMembers(staffCtx, pool, q, 12)
		if serr != nil || len(res) != 0 {
			t.Fatalf("SearchMembers(%q) 应返回空防止枚举，实际 len=%d err=%v", q, len(res), serr)
		}
	}
	found, serr := loyalty.SearchMembers(staffCtx, pool, "8000", 12)
	if serr != nil || len(found) != 1 {
		t.Fatalf("后4位 8000 应命中 1 人: len=%d err=%v", len(found), serr)
	}

	renderer := ui.MustRenderer(web.TemplatesFS, nil, func() string { return "PourOps" })
	bus := event.NewEventBus()
	var subjects []string
	var mu sync.Mutex
	bus.Subscribe(func(ev event.Event) {
		mu.Lock()
		subjects = append(subjects, ev.Subject)
		mu.Unlock()
	}, event.EventMemberRecharged)
	svc := NewService(pool, renderer, bus, ManualGateway{}, NoopPrinter{})
	svc.SetSettingsStore(settings.NewSettingsStore(pool, "PourOps"))

	// M5: 店员查看收款凭证页手机号也必须脱敏
	recPayPage := httptest.NewRecorder()
	reqPayPage := httptest.NewRequest(http.MethodGet, "/pos/pay/"+strconv.FormatInt(payRes.PaymentID, 10), nil).WithContext(staffCtx)
	reqPayPage.SetPathValue("id", strconv.FormatInt(payRes.PaymentID, 10))
	svc.PosPayPage(recPayPage, reqPayPage)
	if recPayPage.Code != http.StatusOK || strings.Contains(recPayPage.Body.String(), "13812348000") ||
		!strings.Contains(recPayPage.Body.String(), "138****8000") {
		t.Fatalf("店员收款页应脱敏手机号: code=%d", recPayPage.Code)
	}

	recSearch := httptest.NewRecorder()
	reqSearch := httptest.NewRequest(http.MethodGet, "/pos/members/search?q=8000", nil).WithContext(staffCtx)
	svc.PosMemberSearch(recSearch, reqSearch)
	var searchBody struct {
		Members []memberDTO `json:"members"`
	}
	if err := json.Unmarshal(recSearch.Body.Bytes(), &searchBody); err != nil || len(searchBody.Members) != 1 {
		t.Fatalf("PosMemberSearch failed: code=%d body=%s err=%v", recSearch.Code, recSearch.Body.String(), err)
	}
	if searchBody.Members[0].Phone != "138****8000" {
		t.Fatalf("店员检索结果手机号应脱敏为 138****8000，实际 %q", searchBody.Members[0].Phone)
	}

	recMgrSearch := httptest.NewRecorder()
	reqMgrSearch := httptest.NewRequest(http.MethodGet, "/pos/members/search?q=8000", nil).WithContext(mgrCtx)
	svc.PosMemberSearch(recMgrSearch, reqMgrSearch)
	var mgrBody struct {
		Members []memberDTO `json:"members"`
	}
	if err := json.Unmarshal(recMgrSearch.Body.Bytes(), &mgrBody); err != nil || mgrBody.Members[0].Phone != "13812348000" {
		t.Fatalf("店长检索结果应保留明文手机号，实际 %+v err=%v", mgrBody.Members, err)
	}

	// PosMemberRecharge 发布的事件 Subject 不能带手机号
	rcForm := url.Values{"pay_amount": {"100"}, "bonus_amount": {"0"}, "pay_method": {"cash"}}
	reqRC := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(rcForm.Encode())).WithContext(staffCtx)
	reqRC.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqRC.SetPathValue("id", strconv.FormatInt(memberID, 10))
	recRC := httptest.NewRecorder()
	svc.PosMemberRecharge(recRC, reqRC)
	if recRC.Code != http.StatusOK {
		t.Fatalf("PosMemberRecharge failed: %d %s", recRC.Code, recRC.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(subjects) != 1 || strings.Contains(subjects[0], "13812348000") {
		t.Fatalf("Webhook 事件 subject 不得含完整手机号: %v", subjects)
	}

	// L4: 金额上限保护
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberID, 20000000, 0, "cash", "超上限", "rc-cap"); err == nil {
		t.Fatal("超 ¥100,000 充值必须被 UserErr 拒绝")
	}

	// L6: 快捷建档传入不存在月卡时，应在创建会员之前先拦截，不留孤儿会员
	badQuick := url.Values{"name": {"孤儿检查"}, "phone": {"13899990000"}, "pass_plan_id": {"999999"}}
	reqQuick := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(badQuick.Encode())).WithContext(staffCtx)
	reqQuick.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recQuick := httptest.NewRecorder()
	svc.PosMemberQuickCreate(recQuick, reqQuick)
	if recQuick.Code != http.StatusBadRequest {
		t.Fatalf("不存在的 pass_plan_id 应返回 400: %d", recQuick.Code)
	}
	if cnt := qInt(t, pool, `select count(*)::int from members where phone='13899990000'`); cnt != 0 {
		t.Fatalf("预校验失败不应先创建会员，实际 count=%d", cnt)
	}
}

func TestExpiredFreeFlowOrderAutoClosesOnReopenAndRemoveTempSpot(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	var beerID, kegID int64
	if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('1', '测试厂牌', '畅饮拉格', 4000, true) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 20000, now(), now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	ruleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "到期自动关单畅饮", Kind: "free_flow", FixedCents: 10000, AllowedTaps: "1-4", MaxUnitCents: 5000,
		AllowStaff: true, Active: true, SortOrder: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	memberA, err := loyalty.QuickCreateMember(ctx, pool, "离店会员A", "13800006101")
	if err != nil {
		t.Fatal(err)
	}

	// 1. bar-1 绑定会员A -> 开通畅饮 -> 记账 1 杯 ¥0 啤酒 -> 过期后 ListSpots 显示空台 -> EnsureOrder 关旧单并开全新空单
	oldOrderID, err := EnsureOrder(ctx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := BindOrderMember(ctx, pool, oldOrderID, memberA); err != nil {
		t.Fatal(err)
	}
	if _, err := StartOrderFreeFlow(ctx, pool, ManualGateway{}, oldOrderID, ruleID, FreeFlowStartOptions{
		Method: "cash", IdempotencyKey: "ff-exp-bar1", ActorRole: ui.RoleManager,
	}); err != nil {
		t.Fatalf("开通 bar-1 畅饮失败: %v", err)
	}
	if err := AddBeerOrderItem(ctx, pool, oldOrderID, kegID, 330); err != nil {
		t.Fatal(err)
	}
	pourRes, err := PayItemsWithOptions(ctx, pool, ManualGateway{}, oldOrderID, unpaidIDs(t, pool, oldOrderID), PayOptions{
		IdempotencyKey: "ff-exp-bar1-pour",
	})
	if err != nil {
		t.Fatalf("记账畅饮啤酒失败: %v", err)
	}
	if pourRes.AmountCents != 0 || pourRes.FreeFlowCups != 1 || pourRes.Closed {
		t.Fatalf("畅饮记账结果异常: %+v", pourRes)
	}

	execSQL(t, pool, `update order_free_flows set started_at = now() - interval '25 hours', expires_at = now() - interval '1 minute' where order_id=$1`, oldOrderID)

	spots, err := ListSpots(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	var foundBar1 bool
	for _, sp := range spots {
		if sp.Key == "bar-1" {
			foundBar1 = true
			if sp.Busy() || sp.FreeFlowActive || sp.Items != 0 {
				t.Fatalf("过期且无未结商品的 bar-1 应显示空闲，实际 %+v", sp)
			}
		}
	}
	if !foundBar1 {
		t.Fatal("ListSpots 未返回 bar-1")
	}

	newOrderID, err := EnsureOrder(ctx, pool, "bar-1")
	if err != nil {
		t.Fatalf("重开 bar-1 失败: %v", err)
	}
	if newOrderID == oldOrderID {
		t.Fatalf("过期空台重开应生成新订单，却复用了旧单 #%d", oldOrderID)
	}
	oldOv, err := LoadOrder(ctx, pool, oldOrderID)
	if err != nil {
		t.Fatal(err)
	}
	if !oldOv.Closed || oldOv.FreeFlow != nil {
		t.Fatalf("旧单应被自动关闭且无生效畅饮，实际 closed=%v ff=%+v", oldOv.Closed, oldOv.FreeFlow)
	}
	var oldFFStatus string
	if err := pool.QueryRow(ctx, `select status from order_free_flows where order_id=$1`, oldOrderID).Scan(&oldFFStatus); err != nil || oldFFStatus != "ended" {
		t.Fatalf("旧单畅饮状态应自动标为 ended，实际 status=%q err=%v", oldFFStatus, err)
	}
	newOv, err := LoadOrder(ctx, pool, newOrderID)
	if err != nil {
		t.Fatal(err)
	}
	if newOv.Closed || newOv.MemberID != nil || newOv.Member != nil || newOv.FreeFlow != nil {
		t.Fatalf("新单不应继承旧单会员或畅饮状态，实际 closed=%v memberID=%v member=%+v ff=%+v",
			newOv.Closed, newOv.MemberID, newOv.Member, newOv.FreeFlow)
	}

	// 2. 临时台位 temp-1 开通畅饮并记账 ¥0 啤酒 -> 过期后 RemoveTempSpot 应自动结清旧单并顺利删除临时台位
	if err := AddTempSpot(ctx, pool); err != nil {
		t.Fatalf("AddTempSpot 失败: %v", err)
	}
	tempOrderID, err := EnsureOrder(ctx, pool, "temp-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StartOrderFreeFlow(ctx, pool, ManualGateway{}, tempOrderID, ruleID, FreeFlowStartOptions{
		Method: "cash", IdempotencyKey: "ff-exp-temp1", ActorRole: ui.RoleManager,
	}); err != nil {
		t.Fatalf("开通 temp-1 畅饮失败: %v", err)
	}
	if err := AddBeerOrderItem(ctx, pool, tempOrderID, kegID, 330); err != nil {
		t.Fatal(err)
	}
	tempPour, err := PayItemsWithOptions(ctx, pool, ManualGateway{}, tempOrderID, unpaidIDs(t, pool, tempOrderID), PayOptions{
		IdempotencyKey: "ff-exp-temp1-pour",
	})
	if err != nil {
		t.Fatalf("temp-1 记账畅饮啤酒失败: %v", err)
	}
	if tempPour.AmountCents != 0 || tempPour.FreeFlowCups != 1 || tempPour.Closed {
		t.Fatalf("temp-1 畅饮记账结果异常: %+v", tempPour)
	}
	if err := RemoveTempSpot(ctx, pool); err == nil {
		t.Fatal("畅饮尚未到期时不应允许删除 temp-1")
	}

	execSQL(t, pool, `update order_free_flows set started_at = now() - interval '25 hours', expires_at = now() - interval '1 minute' where order_id=$1`, tempOrderID)

	if err := RemoveTempSpot(ctx, pool); err != nil {
		t.Fatalf("畅饮到期且无未结商品后 RemoveTempSpot 应成功，实际报错: %v", err)
	}
	tempOv, err := LoadOrder(ctx, pool, tempOrderID)
	if err != nil {
		t.Fatal(err)
	}
	if !tempOv.Closed || tempOv.FreeFlow != nil {
		t.Fatalf("删除临时台位后过期畅饮旧单应已关闭，实际 closed=%v ff=%+v", tempOv.Closed, tempOv.FreeFlow)
	}
	var tempFFStatus string
	if err := pool.QueryRow(ctx, `select status from order_free_flows where order_id=$1`, tempOrderID).Scan(&tempFFStatus); err != nil || tempFFStatus != "ended" {
		t.Fatalf("temp-1 过期畅饮状态应自动标为 ended，实际 status=%q err=%v", tempFFStatus, err)
	}
	spotsAfter, err := ListSpots(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, sp := range spotsAfter {
		if sp.Key == "temp-1" {
			t.Fatalf("RemoveTempSpot 成功后列表不应再包含 temp-1: %+v", sp)
		}
	}
}

func TestPosMemberQuickCreateAtomicityAndEvents(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	renderer := ui.MustRenderer(web.TemplatesFS, nil, func() string { return "PourOps" })
	bus := event.NewEventBus()
	var mu sync.Mutex
	var rechargedEvs, passEvs []event.Event
	bus.Subscribe(func(ev event.Event) {
		mu.Lock()
		rechargedEvs = append(rechargedEvs, ev)
		mu.Unlock()
	}, event.EventMemberRecharged)
	bus.Subscribe(func(ev event.Event) {
		mu.Lock()
		passEvs = append(passEvs, ev)
		mu.Unlock()
	}, event.EventPassPurchased)

	svc := NewService(pool, renderer, bus, ManualGateway{}, NoopPrinter{})
	svc.SetSettingsStore(settings.NewSettingsStore(pool, "PourOps"))

	disabledPlanID, err := loyalty.SavePassPlan(mgrCtx, pool, loyalty.PassPlan{
		Name: "已停用月卡方案", PriceCents: 19900, DurationDays: 31, Scope: "beer",
		BenefitType: "free_quota", DailyLimit: 1, Active: false, SortOrder: 95,
	})
	if err != nil {
		t.Fatal(err)
	}
	activePlanID, err := loyalty.SavePassPlan(mgrCtx, pool, loyalty.PassPlan{
		Name: "快捷开卡月卡方案", PriceCents: 29900, DurationDays: 31, Scope: "beer",
		BenefitType: "free_quota", DailyLimit: 1, Active: true, SortOrder: 96,
	})
	if err != nil {
		t.Fatal(err)
	}

	postQuick := func(form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/pos/members/quick", strings.NewReader(form.Encode())).WithContext(mgrCtx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		svc.PosMemberQuickCreate(rec, req)
		return rec
	}

	// 1. 只填赠金不填充值实收 -> 400 且不创建会员
	recBonusOnly := postQuick(url.Values{
		"name":                  {"仅填赠金"},
		"phone":                 {"13800006201"},
		"recharge_pay_amount":   {""},
		"recharge_bonus_amount": {"20"},
	})
	if recBonusOnly.Code != http.StatusBadRequest {
		t.Fatalf("未填实收只填赠金应返回 400，实际 %d body=%s", recBonusOnly.Code, recBonusOnly.Body.String())
	}
	if cnt := qInt(t, pool, `select count(*)::int from members where phone='13800006201'`); cnt != 0 {
		t.Fatalf("校验失败不应创建会员，实际 count=%d", cnt)
	}

	// 2. 充值 100 + 不存在的 pass_plan_id -> 400 且整事务回滚（0 会员、0 余额流水）
	recInvalidPlan := postQuick(url.Values{
		"name":                {"无效月卡回滚"},
		"phone":               {"13800006202"},
		"recharge_pay_amount": {"100"},
		"recharge_method":     {"qr"},
		"pass_plan_id":        {"999999"},
		"pass_method":         {"cash"},
	})
	if recInvalidPlan.Code != http.StatusBadRequest {
		t.Fatalf("充值+无效月卡应返回 400，实际 %d body=%s", recInvalidPlan.Code, recInvalidPlan.Body.String())
	}
	if cnt := qInt(t, pool, `select count(*)::int from members where phone='13800006202'`); cnt != 0 {
		t.Fatalf("无效月卡回滚后不应留孤儿会员，实际 count=%d", cnt)
	}
	if cnt := qInt(t, pool, `select count(*)::int from member_balance_txns`); cnt != 0 {
		t.Fatalf("无效月卡回滚后不应残留余额流水，实际 count=%d", cnt)
	}

	// 3. 充值 100 + 赠金 20 + 已停用 pass_plan_id -> 400 且整事务回滚（0 会员、0 余额流水、0 事件）
	recDisabledPlan := postQuick(url.Values{
		"name":                  {"停用月卡回滚"},
		"phone":                 {"13800006203"},
		"recharge_pay_amount":   {"100"},
		"recharge_bonus_amount": {"20"},
		"recharge_method":       {"qr"},
		"pass_plan_id":          {strconv.FormatInt(disabledPlanID, 10)},
		"pass_method":           {"cash"},
	})
	if recDisabledPlan.Code != http.StatusBadRequest {
		t.Fatalf("充值+已停用月卡应返回 400，实际 %d body=%s", recDisabledPlan.Code, recDisabledPlan.Body.String())
	}
	if cnt := qInt(t, pool, `select count(*)::int from members where phone='13800006203'`); cnt != 0 {
		t.Fatalf("已停用月卡回滚后不应留孤儿会员，实际 count=%d", cnt)
	}
	if cnt := qInt(t, pool, `select count(*)::int from member_balance_txns`); cnt != 0 {
		t.Fatalf("已停用月卡回滚后不应残留余额流水，实际 count=%d", cnt)
	}
	mu.Lock()
	if len(rechargedEvs) != 0 || len(passEvs) != 0 {
		mu.Unlock()
		t.Fatalf("回滚路径不得发布事件，实际 recharged=%d pass=%d", len(rechargedEvs), len(passEvs))
	}
	mu.Unlock()

	// 4. 合法快捷建档 + 充值 + 办月卡 + 绑定未结台位 -> 200、全量落账、两类事件各发 1 次
	orderID, err := EnsureOrder(mgrCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	recOK := postQuick(url.Values{
		"name":                  {"原子建档会员"},
		"phone":                 {"13800006204"},
		"recharge_pay_amount":   {"200"},
		"recharge_bonus_amount": {"20"},
		"recharge_method":       {"qr"},
		"pass_plan_id":          {strconv.FormatInt(activePlanID, 10)},
		"pass_method":           {"cash"},
		"order_id":              {strconv.FormatInt(orderID, 10)},
		"idempotency_key":       {"quick-atomic-ok-1"},
	})
	if recOK.Code != http.StatusOK {
		t.Fatalf("合法快捷建档应返回 200，实际 %d body=%s", recOK.Code, recOK.Body.String())
	}
	var resp struct {
		Member *memberDTO `json:"member"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &resp); err != nil || resp.Member == nil || resp.Member.ID <= 0 {
		t.Fatalf("快捷建档响应解析异常: body=%s err=%v", recOK.Body.String(), err)
	}
	if resp.Member.BalanceCents != 22000 || resp.Member.ActivePass == nil || resp.Member.ActivePass.PlanName != "快捷开卡月卡方案" {
		t.Fatalf("快捷建档返回会员状态不对: %+v", resp.Member)
	}

	ov, err := LoadOrder(mgrCtx, pool, orderID)
	if err != nil {
		t.Fatal(err)
	}
	if ov.MemberID == nil || *ov.MemberID != resp.Member.ID {
		t.Fatalf("快捷建档后订单应绑定新会员 #%d，实际 memberID=%v", resp.Member.ID, ov.MemberID)
	}
	if bal := qInt(t, pool, `select balance_cents from members where id=$1`, resp.Member.ID); bal != 22000 {
		t.Fatalf("会员余额应为 22000，实际 %d", bal)
	}
	if txns := qInt(t, pool, `select count(*)::int from member_balance_txns where member_id=$1`, resp.Member.ID); txns != 2 {
		t.Fatalf("应落账充值与赠金共 2 条余额流水，实际 %d", txns)
	}
	if passes := qInt(t, pool, `select count(*)::int from member_passes where member_id=$1 and status='active'`, resp.Member.ID); passes != 1 {
		t.Fatalf("应落账 1 张有效月卡，实际 %d", passes)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(rechargedEvs) != 1 || len(passEvs) != 1 {
		t.Fatalf("应分别发布 1 次充值事件和 1 次购卡事件，实际 recharged=%d pass=%d", len(rechargedEvs), len(passEvs))
	}
}

func TestMixedPaymentExpectedExternalCentsGuard(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	keg := seedKeg(t, pool, 5000)
	memberID, err := loyalty.QuickCreateMember(ctx, pool, "混合支付并发会员", "13800006301")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(ctx, pool, memberID, 5000, 0, "qr", "初始充值", "rc-ext-guard"); err != nil {
		t.Fatal(err)
	}

	orderID, err := EnsureOrder(ctx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := BindOrderMember(ctx, pool, orderID, memberID); err != nil {
		t.Fatal(err)
	}
	if err := AddOrderItem(ctx, pool, orderID, "beer", keg, "测试酒厂 · 测试IPA", 5000, 330); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, orderID)

	prev, _, err := PreviewCheckout(ctx, pool, orderID, ids, PayOptions{
		MemberID:   &memberID,
		UseBalance: true,
		Method:     "qr",
	})
	if err != nil {
		t.Fatalf("预览失败: %v", err)
	}
	if prev.AmountCents != 5000 || prev.BalancePaidCents != 5000 || prev.ExternalPaidCents != 0 {
		t.Fatalf("预期预览为应收 5000 / 储值 5000 / 外部补差 0，实际 %+v", prev)
	}

	// 结账前会员余额被并发扣减到 0
	if err := loyalty.AdjustMemberBalance(ctx, pool, memberID, -5000, "并发扣除全部余额"); err != nil {
		t.Fatal(err)
	}

	expTotal := prev.AmountCents
	expExternal := prev.ExternalPaidCents
	_, err = PayItemsWithOptions(ctx, pool, ManualGateway{}, orderID, ids, PayOptions{
		MemberID:              &memberID,
		UseBalance:            true,
		Method:                "qr",
		ExpectedTotalCents:    &expTotal,
		ExpectedExternalCents: &expExternal,
		IdempotencyKey:        "pay-ext-guard-1",
	})
	if err == nil {
		t.Fatal("储值余额归零导致外部补差变为 5000 时，校验 ExpectedExternalCents=0 必须拦截失败")
	}
	if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("外部补差变动拦截应返回 UserErr，实际 err=%v", err)
	}
	if pays := qInt(t, pool, `select count(*)::int from payments where order_id=$1`, orderID); pays != 0 {
		t.Fatalf("被拦截后不应写入支付记录，实际 payments=%d", pays)
	}
	if unpaid := qInt(t, pool, `select count(*)::int from order_items where order_id=$1 and paid_at is null`, orderID); unpaid != 1 {
		t.Fatalf("被拦截后商品应保持未付，实际 unpaid=%d", unpaid)
	}

	// 刷新预览确认补差 5000 后再提交应正常结清
	prev2, _, err := PreviewCheckout(ctx, pool, orderID, ids, PayOptions{
		MemberID:   &memberID,
		UseBalance: true,
		Method:     "qr",
	})
	if err != nil || prev2.BalancePaidCents != 0 || prev2.ExternalPaidCents != 5000 {
		t.Fatalf("余额归零后刷新预览应显示外部补差 5000，实际 prev=%+v err=%v", prev2, err)
	}
	expExt2 := prev2.ExternalPaidCents
	res, err := PayItemsWithOptions(ctx, pool, ManualGateway{}, orderID, ids, PayOptions{
		MemberID:              &memberID,
		UseBalance:            true,
		Method:                "qr",
		ExpectedTotalCents:    &expTotal,
		ExpectedExternalCents: &expExt2,
		IdempotencyKey:        "pay-ext-guard-2",
	})
	if err != nil || res.BalancePaidCents != 0 || res.ExternalPaidCents != 5000 || res.Method != "qr" {
		t.Fatalf("刷新核对补差后结账应成功，实际 res=%+v err=%v", res, err)
	}
}

func TestPayMethodValidationAndZeroAmountAutoMethod(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	var beerID, kegID int64
	if err := pool.QueryRow(mgrCtx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('1', '测试厂牌', '测试皮尔森', 4000, true) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(mgrCtx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 20000, now(), now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}

	// 1. 付费结账禁止客户端伪造内部结算方式 comp / pass / free_flow
	ordComp, err := EnsureOrder(mgrCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBeerOrderItem(mgrCtx, pool, ordComp, kegID, 330); err != nil {
		t.Fatal(err)
	}
	idsComp := unpaidIDs(t, pool, ordComp)
	for _, badMethod := range []string{"comp", "pass", "free_flow"} {
		_, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, ordComp, idsComp, PayOptions{
			Method: badMethod,
		})
		if err == nil {
			t.Fatalf("付费结账传入非法方式 %q 应被拒绝", badMethod)
		}
		if _, ok := platform.UserErrorMessage(err); !ok {
			t.Fatalf("非法方式 %q 应返回 UserErr，实际 %v", badMethod, err)
		}
	}
	if pays := qInt(t, pool, `select count(*)::int from payments where order_id=$1`, ordComp); pays != 0 {
		t.Fatalf("非法方式拦截后不应有支付记录，实际 %d", pays)
	}

	// 2. ¥0 结账 + comp 免单规则（即使前端传 cash）-> 自动记录 method="comp"
	compRuleID, err := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name: "测试全额免单", Kind: "comp", Scope: "all", AllowStaff: false, Active: true, SortOrder: 90,
	})
	if err != nil {
		t.Fatal(err)
	}
	resComp, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, ordComp, idsComp, PayOptions{
		Method:         "cash",
		DiscountRuleID: &compRuleID,
		IdempotencyKey: "zero-method-comp",
	})
	if err != nil {
		t.Fatalf("免单规则结账失败: %v", err)
	}
	if resComp.AmountCents != 0 || resComp.Method != "comp" {
		t.Fatalf("免单规则 ¥0 结账应自动记为 method=comp，实际 amount=%d method=%q", resComp.AmountCents, resComp.Method)
	}
	var dbMethod string
	if err := pool.QueryRow(mgrCtx, `select method from payments where id=$1`, resComp.PaymentID).Scan(&dbMethod); err != nil || dbMethod != "comp" {
		t.Fatalf("payments.method 应持久化为 comp，实际 %q err=%v", dbMethod, err)
	}

	// 3. ¥0 结账 + 畅饮啤酒（即使前端传 card）-> 自动记录 method="free_flow"
	ffRuleID, err := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name: "自动方式畅饮", Kind: "free_flow", FixedCents: 10000, AllowedTaps: "1-4", MaxUnitCents: 5000,
		AllowStaff: true, Active: true, SortOrder: 91,
	})
	if err != nil {
		t.Fatal(err)
	}
	ordFF, err := EnsureOrder(mgrCtx, pool, "bar-2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StartOrderFreeFlow(mgrCtx, pool, ManualGateway{}, ordFF, ffRuleID, FreeFlowStartOptions{
		Method: "cash", IdempotencyKey: "zero-method-ff-start", ActorRole: ui.RoleManager,
	}); err != nil {
		t.Fatal(err)
	}
	if err := AddBeerOrderItem(mgrCtx, pool, ordFF, kegID, 330); err != nil {
		t.Fatal(err)
	}
	resFF, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, ordFF, unpaidIDs(t, pool, ordFF), PayOptions{
		Method:         "card",
		IdempotencyKey: "zero-method-ff-pour",
	})
	if err != nil {
		t.Fatalf("畅饮 ¥0 出酒记账失败: %v", err)
	}
	if resFF.AmountCents != 0 || resFF.FreeFlowCups != 1 || resFF.Method != "free_flow" {
		t.Fatalf("畅饮 ¥0 出酒应自动记为 method=free_flow，实际 %+v", resFF)
	}
	if err := pool.QueryRow(mgrCtx, `select method from payments where id=$1`, resFF.PaymentID).Scan(&dbMethod); err != nil || dbMethod != "free_flow" {
		t.Fatalf("payments.method 应持久化为 free_flow，实际 %q err=%v", dbMethod, err)
	}

	// 4. ¥0 结账 + 月卡免单（即使前端传 cash）-> 自动记录 method="pass"
	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "月卡自动方式会员", "13800006401")
	if err != nil {
		t.Fatal(err)
	}
	passPlanID, err := loyalty.SavePassPlan(mgrCtx, pool, loyalty.PassPlan{
		Name: "全额免杯测试月卡", PriceCents: 19900, DurationDays: 31, Scope: "beer",
		BenefitType: "free_quota", DailyLimit: 1, Active: true, SortOrder: 92,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.IssuePass(mgrCtx, pool, memberID, passPlanID, "cash", "发卡", "zero-method-pass-issue"); err != nil {
		t.Fatal(err)
	}
	ordPass, err := EnsureOrder(mgrCtx, pool, "bar-3")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBeerOrderItem(mgrCtx, pool, ordPass, kegID, 330); err != nil {
		t.Fatal(err)
	}
	resPass, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, ordPass, unpaidIDs(t, pool, ordPass), PayOptions{
		MemberID:       &memberID,
		UsePass:        true,
		Method:         "cash",
		IdempotencyKey: "zero-method-pass-pay",
	})
	if err != nil {
		t.Fatalf("月卡 ¥0 免单结账失败: %v", err)
	}
	if resPass.AmountCents != 0 || resPass.PassCupsUsed != 1 || resPass.Method != "pass" {
		t.Fatalf("月卡 ¥0 免单应自动记为 method=pass，实际 %+v", resPass)
	}
	if err := pool.QueryRow(mgrCtx, `select method from payments where id=$1`, resPass.PaymentID).Scan(&dbMethod); err != nil || dbMethod != "pass" {
		t.Fatalf("payments.method 应持久化为 pass，实际 %q err=%v", dbMethod, err)
	}
}

func TestPosPreviewPayStaffRBACAntiEnumeration(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	staffCtx := platform.WithActorRole(platform.WithActor(context.Background(), "staff1"), ui.RoleStaff)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	keg := seedKeg(t, pool, 4500)
	memberA, err := loyalty.QuickCreateMember(mgrCtx, pool, "绑定会员A", "13800006501")
	if err != nil {
		t.Fatal(err)
	}
	memberB, err := loyalty.QuickCreateMember(mgrCtx, pool, "未绑定会员B", "13800006502")
	if err != nil {
		t.Fatal(err)
	}

	orderID, err := EnsureOrder(staffCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddOrderItem(staffCtx, pool, orderID, "beer", keg, "测试酒厂 · 测试IPA", 4500, 330); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, orderID)

	renderer := ui.MustRenderer(web.TemplatesFS, nil, func() string { return "PourOps" })
	svc := NewService(pool, renderer, nil, ManualGateway{}, NoopPrinter{})
	svc.SetSettingsStore(settings.NewSettingsStore(pool, "PourOps"))

	callPreview := func(ctx context.Context, mid int64) *httptest.ResponseRecorder {
		form := url.Values{
			"items":     {strconv.FormatInt(ids[0], 10)},
			"member_id": {strconv.FormatInt(mid, 10)},
		}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode())).WithContext(ctx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetPathValue("id", strconv.FormatInt(orderID, 10))
		rec := httptest.NewRecorder()
		svc.PosPreviewPay(rec, req)
		return rec
	}

	// 1. 订单未绑定任何会员时，店员传任意 member_id 必须返回 403
	if rec := callPreview(staffCtx, memberA); rec.Code != http.StatusForbidden {
		t.Fatalf("未绑定会员的订单，店员传 member_id 试算应返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. 订单绑定会员A后：店员传会员B返回 403；传已绑定的会员A返回 200 且脱敏；店长传会员B允许 200
	if err := BindOrderMember(staffCtx, pool, orderID, memberA); err != nil {
		t.Fatal(err)
	}
	if rec := callPreview(staffCtx, memberB); rec.Code != http.StatusForbidden {
		t.Fatalf("店员试算非本单绑定会员应返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	recBound := callPreview(staffCtx, memberA)
	if recBound.Code != http.StatusOK || strings.Contains(recBound.Body.String(), "13800006501") ||
		!strings.Contains(recBound.Body.String(), "138****6501") {
		t.Fatalf("店员试算已绑定会员应返回 200 且脱敏手机号，实际 code=%d body=%s", recBound.Code, recBound.Body.String())
	}
	if recMgr := callPreview(mgrCtx, memberB); recMgr.Code != http.StatusOK {
		t.Fatalf("店长试算未绑定会员应返回 200，实际 %d body=%s", recMgr.Code, recMgr.Body.String())
	}
}

func TestStartOrderFreeFlowReplayConsistencyAndKeyIsolation(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	var beerID, kegID int64
	if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('1', '测试厂牌', '重放校验拉格', 4000, true) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 20000, now(), now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	retailID := seedRetail(t, pool, 2000, 500, 5)
	ruleID, err := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "重放一致性畅饮", Kind: "free_flow", FixedCents: 10000, AllowedTaps: "1-4", MaxUnitCents: 5000,
		AllowStaff: true, Active: true, SortOrder: 93,
	})
	if err != nil {
		t.Fatal(err)
	}

	orderID, err := EnsureOrder(ctx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBeerOrderItem(ctx, pool, orderID, kegID, 330); err != nil {
		t.Fatal(err)
	}
	if err := AddRetailOrderItem(ctx, pool, orderID, retailID); err != nil {
		t.Fatal(err)
	}

	// 先对零售做一笔普通部分结账（保持订单开启），占用幂等键 "shared-regular-key"
	ov, err := LoadOrder(ctx, pool, orderID)
	if err != nil {
		t.Fatal(err)
	}
	var retailLineID int64
	for _, it := range ov.Unpaid {
		if it.Kind == "retail" {
			retailLineID = it.ID
		}
	}
	if retailLineID == 0 {
		t.Fatal("未找到待结零售明细行")
	}
	if _, err := PayItemsWithOptions(ctx, pool, ManualGateway{}, orderID, []int64{retailLineID}, PayOptions{
		Method:         "cash",
		IdempotencyKey: "shared-regular-key",
	}); err != nil {
		t.Fatalf("普通部分结账失败: %v", err)
	}

	// 1. 复用普通结账的 idempotency_key 调用 StartOrderFreeFlow 必须被 UserErr 拒绝
	_, err = StartOrderFreeFlow(ctx, pool, ManualGateway{}, orderID, ruleID, FreeFlowStartOptions{
		Method:         "cash",
		IdempotencyKey: "shared-regular-key",
		ActorRole:      ui.RoleManager,
	})
	if err == nil {
		t.Fatal("复用普通结账幂等键开通畅饮应被拒绝")
	}
	if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("复用普通结账幂等键应返回 UserErr，实际 err=%v", err)
	}
	if cnt := qInt(t, pool, `select count(*)::int from order_free_flows where order_id=$1`, orderID); cnt != 0 {
		t.Fatalf("被拒绝后不应创建畅饮记录，实际 count=%d", cnt)
	}

	// 2. 正常开通后按同幂等键重放：必须返回 Replayed=true 且 FreeFlowCups == 0（不能把 free_flow 收费行错算成 1 杯）
	startRes, err := StartOrderFreeFlow(ctx, pool, ManualGateway{}, orderID, ruleID, FreeFlowStartOptions{
		Method:         "cash",
		IdempotencyKey: "ff-replay-consistent-1",
		ActorRole:      ui.RoleManager,
	})
	if err != nil {
		t.Fatalf("开通畅饮失败: %v", err)
	}
	if startRes.Replayed || startRes.FreeFlowCups != 0 || startRes.AmountCents != 10000 || startRes.FreeFlowID == nil {
		t.Fatalf("首次开通畅饮返回异常: %+v", startRes)
	}

	replayRes, err := StartOrderFreeFlow(ctx, pool, ManualGateway{}, orderID, ruleID, FreeFlowStartOptions{
		Method:         "cash",
		IdempotencyKey: "ff-replay-consistent-1",
		ActorRole:      ui.RoleManager,
	})
	if err != nil {
		t.Fatalf("重放 StartOrderFreeFlow 失败: %v", err)
	}
	if !replayRes.Replayed || replayRes.PaymentID != startRes.PaymentID || replayRes.FreeFlowCups != 0 ||
		replayRes.AmountCents != 10000 || replayRes.FreeFlowID == nil || *replayRes.FreeFlowID != *startRes.FreeFlowID ||
		replayRes.FreeFlowExpiresAt == nil {
		t.Fatalf("重放 StartOrderFreeFlow 结果不一致（尤其 FreeFlowCups 应为 0）: %+v", replayRes)
	}
}
