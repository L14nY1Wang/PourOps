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
	"pourops/internal/ui"
	"pourops/migrations"
	"pourops/web"
)

func TestPosLoyaltyDiscountsPermissionsAndReconciliation(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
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
	pool := platform.NewTestPool(t, migrations.FS)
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
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), ui.RoleBoss)

	keg := seedKeg(t, pool, 4000)
	memberID, err := loyalty.QuickCreateMember(ctx, pool, "回滚会员", "13600003333")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(ctx, pool, memberID, 10000, 0, "qr", "充值", "rc-rb"); err != nil {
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
		MemberID: &memberID,
		UsePass:  true,
		Method:   "balance",
	}); err == nil {
		t.Fatal("网关报错应回滚整笔交易")
	}

	if got := qInt(t, pool, `select balance_cents from members where id=$1`, memberID); got != 10000 {
		t.Fatalf("回滚后余额应保持 10000，实际 %d", got)
	}
	if got := qInt(t, pool, `select count(*)::int from member_pass_usages where member_id=$1`, memberID); got != 0 {
		t.Fatalf("回滚后不应记录月卡核销: %d", got)
	}
	if got := qInt(t, pool, `select used_total from member_passes where member_id=$1`, memberID); got != 0 {
		t.Fatalf("回滚后月卡 used_total 应保持 0，实际 %d", got)
	}
}

func TestPosFreeFlowUpfrontPourAndEndLifecycle(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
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
	if spentAfterExtra != 21300 || ordersAfterExtra != 2 || pointsAfterExtra != 213 {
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
	pool := platform.NewTestPool(t, migrations.FS)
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
	pool := platform.NewTestPool(t, migrations.FS)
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
