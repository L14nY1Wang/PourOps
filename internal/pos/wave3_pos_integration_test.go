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
	"sync/atomic"
	"testing"

	"pourops/internal/event"
	"pourops/internal/inventory"
	"pourops/internal/loyalty"
	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/testutil"
	"pourops/internal/ui"
	"pourops/migrations"
)

type countingGateway struct {
	calls atomic.Int32
	err   error
}

func (g *countingGateway) Name() string { return "counting-gw" }
func (g *countingGateway) Settle(_ context.Context, _ PaymentRequest) (PaymentResult, error) {
	g.calls.Add(1)
	if g.err != nil {
		return PaymentResult{}, g.err
	}
	return PaymentResult{Provider: "counting-gw", Reference: "cnt-ref"}, nil
}

type ctxCapturingPrinter struct {
	mu      sync.Mutex
	called  bool
	ctxErr  error
	hasDead bool
	actor   string
}

func (p *ctxCapturingPrinter) Name() string { return "ctx-printer" }
func (p *ctxCapturingPrinter) Print(ctx context.Context, r Receipt) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.called = true
	p.ctxErr = ctx.Err()
	_, p.hasDead = ctx.Deadline()
	p.actor = r.Actor
	return nil
}

func TestWave3StaffPayCrossMemberRejected(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	staffCtx := platform.WithActorRole(platform.WithActor(context.Background(), "staff1"), ui.RoleStaff)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	keg := seedKeg(t, pool, 4000)
	memberA, err := loyalty.QuickCreateMember(mgrCtx, pool, "绑定会员A", "13800007101")
	if err != nil {
		t.Fatal(err)
	}
	memberB, err := loyalty.QuickCreateMember(mgrCtx, pool, "他人会员B", "13800007102")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberA, 10000, 0, "qr", "充值A", "rc-w3-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberB, 10000, 0, "qr", "充值B", "rc-w3-b"); err != nil {
		t.Fatal(err)
	}

	orderID, err := EnsureOrder(staffCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddOrderItem(staffCtx, pool, orderID, "beer", keg, "测试酒厂 · 测试IPA", 4000, 330); err != nil {
		t.Fatal(err)
	}
	ids := unpaidIDs(t, pool, orderID)

	// 1. 订单未绑定任何会员时，staff 显式传 memberB 结账必须被拒绝（防止跨会员盗刷储值/月卡）
	if _, err := PayItemsWithOptions(staffCtx, pool, ManualGateway{}, orderID, ids, PayOptions{
		MemberID:   &memberB,
		UseBalance: true,
		Method:     "balance",
	}); err == nil {
		t.Fatal("未绑会员订单，staff 传他人 member_id 结账必须失败")
	} else if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("跨会员拒付应返回 UserErr，实际 %v", err)
	}
	if got := qInt(t, pool, `select balance_cents from members where id=$1`, memberB); got != 10000 {
		t.Fatalf("他人会员B余额不应被扣减: %d", got)
	}

	// 2. 订单绑定 memberA 后，staff 通过 HTTP PosPay 传 memberB 同样被拒绝
	if err := BindOrderMember(staffCtx, pool, orderID, memberA); err != nil {
		t.Fatal(err)
	}
	svc := NewService(pool, nil, nil, ManualGateway{}, NoopPrinter{})
	svc.SetSettingsStore(settings.NewSettingsStore(pool, "PourOps"))
	form := url.Values{
		"items":       {strconv.FormatInt(ids[0], 10)},
		"member_id":   {strconv.FormatInt(memberB, 10)},
		"use_balance": {"1"},
		"method":      {"balance"},
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode())).WithContext(staffCtx)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", strconv.FormatInt(orderID, 10))
	rec := httptest.NewRecorder()
	svc.PosPay(rec, req)
	_, errFlash := platform.ReadFlashCookies(rec.Result().Cookies())
	if errFlash == "" {
		t.Fatalf("staff HTTP PosPay 跨会员盗刷应跳转错误 Flash，实际空")
	}
	if got := qInt(t, pool, `select count(*)::int from payments where order_id=$1`, orderID); got != 0 {
		t.Fatalf("拒付后不应落账 payments: %d", got)
	}

	// 3. staff 传已绑定的 memberA 正常结账成功
	resA, err := PayItemsWithOptions(staffCtx, pool, ManualGateway{}, orderID, ids, PayOptions{
		MemberID:   &memberA,
		UseBalance: true,
		Method:     "balance",
	})
	if err != nil {
		t.Fatalf("staff 使用本单已绑定会员结账应成功: %v", err)
	}
	if resA.BalancePaidCents != 4000 || resA.MemberID == nil || *resA.MemberID != memberA {
		t.Fatalf("resA unexpected: %+v", resA)
	}

	// 4. 店长/BOSS 允许不先绑定直接指定会员结账
	order2, err := EnsureOrder(mgrCtx, pool, "bar-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddOrderItem(mgrCtx, pool, order2, "beer", keg, "测试酒厂 · 测试IPA", 4000, 330); err != nil {
		t.Fatal(err)
	}
	if _, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, order2, unpaidIDs(t, pool, order2), PayOptions{
		MemberID:   &memberB,
		UseBalance: true,
		Method:     "balance",
	}); err != nil {
		t.Fatalf("店长直接指定会员结账应成功: %v", err)
	}
}

func TestWave3ExternalZeroSkipsGatewayPromoKindAndRetailPaymentLink(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	var beerID, kegID int64
	if err := pool.QueryRow(mgrCtx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('1', '测试酒厂', '拉格', 4500, true) returning id`).Scan(&beerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(mgrCtx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 40000, now(), now()) returning id`, beerID).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	retailID := seedRetail(t, pool, 3000, 1000, 5)

	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "跳过网关测试会员", "13800007201")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberID, 20000, 0, "qr", "充值", "rc-w3-gw"); err != nil {
		t.Fatal(err)
	}
	plans, _ := loyalty.ListPassPlans(mgrCtx, pool, true)
	if _, err := loyalty.IssuePass(mgrCtx, pool, memberID, plans[0].ID, "cash", "发卡", "ps-w3-gw"); err != nil {
		t.Fatal(err)
	}

	// 1. 全额月卡免杯（ExternalPaidCents == 0）-> 跳过 gw.Settle，且 keg_pours 记录 gross_cents=4500 / promo_kind='pass'
	gwFail := &countingGateway{err: platform.UserErr("不应被调用")}
	ordPass, _ := EnsureOrder(mgrCtx, pool, "bar-1")
	_ = AddBeerOrderItem(mgrCtx, pool, ordPass, kegID, 330)
	resPass, err := PayItemsWithOptions(mgrCtx, pool, gwFail, ordPass, unpaidIDs(t, pool, ordPass), PayOptions{
		MemberID: &memberID,
		UsePass:  true,
		Method:   "qr",
	})
	if err != nil {
		t.Fatalf("ExternalPaidCents==0 月卡免单不应调用网关: %v", err)
	}
	if gwFail.calls.Load() != 0 {
		t.Fatalf("月卡全免不应调用网关，实际 calls=%d", gwFail.calls.Load())
	}
	var grossCents, amountCents int
	var promoKind string
	if err := pool.QueryRow(mgrCtx, `select gross_cents, amount_cents, promo_kind from keg_pours where payment_id=$1`, resPass.PaymentID).
		Scan(&grossCents, &amountCents, &promoKind); err != nil {
		t.Fatal(err)
	}
	if grossCents != 4500 || amountCents != 0 || promoKind != "pass" {
		t.Fatalf("月卡 keg_pours 字段异常: gross=%d amount=%d promo_kind=%q", grossCents, amountCents, promoKind)
	}

	// 2. 全额储值付款（ExternalPaidCents == 0）+ 折扣 -> 跳过 gw.Settle，promo_kind='discount'
	ordBal, _ := EnsureOrder(mgrCtx, pool, "bar-2")
	_ = AddBeerOrderItem(mgrCtx, pool, ordBal, kegID, 330)
	resBal, err := PayItemsWithOptions(mgrCtx, pool, gwFail, ordBal, unpaidIDs(t, pool, ordBal), PayOptions{
		MemberID:       &memberID,
		UseBalance:     true,
		Method:         "balance",
		CustomDiscount: &loyalty.CustomDiscount{Kind: "fixed", FixedCents: 500, Scope: "all"},
	})
	if err != nil {
		t.Fatalf("全额储值付款不应调用网关: %v", err)
	}
	if gwFail.calls.Load() != 0 {
		t.Fatalf("全额储值付款不应调用网关，实际 calls=%d", gwFail.calls.Load())
	}
	if err := pool.QueryRow(mgrCtx, `select gross_cents, amount_cents, promo_kind from keg_pours where payment_id=$1`, resBal.PaymentID).
		Scan(&grossCents, &amountCents, &promoKind); err != nil {
		t.Fatal(err)
	}
	if grossCents != 4500 || amountCents != 4000 || promoKind != "discount" {
		t.Fatalf("折扣 keg_pours 字段异常: gross=%d amount=%d promo_kind=%q", grossCents, amountCents, promoKind)
	}

	// 3. 畅饮 ¥0 出酒（ExternalPaidCents == 0）-> 跳过 gw.Settle，promo_kind='free_flow'
	ffRuleID, err := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name: "单人畅饮测试", Kind: "free_flow", FixedCents: 10000, AllowedTaps: "1-4", MaxUnitCents: 5000,
		AllowStaff: true, Active: true, SortOrder: 80,
	})
	if err != nil {
		t.Fatal(err)
	}
	ordFF, _ := EnsureOrder(mgrCtx, pool, "bar-3")
	gwOK := &countingGateway{}
	if _, err := StartOrderFreeFlow(mgrCtx, pool, gwOK, ordFF, ffRuleID, FreeFlowStartOptions{
		Method: "qr", ActorRole: ui.RoleManager,
	}); err != nil {
		t.Fatal(err)
	}
	if gwOK.calls.Load() != 1 {
		t.Fatalf("畅饮收费 ExternalPaidCents>0 应调 1 次网关，实际 %d", gwOK.calls.Load())
	}
	_ = AddBeerOrderItem(mgrCtx, pool, ordFF, kegID, 330)
	resFFPour, err := PayItemsWithOptions(mgrCtx, pool, gwFail, ordFF, unpaidIDs(t, pool, ordFF), PayOptions{})
	if err != nil {
		t.Fatalf("畅饮 ¥0 出酒不应调网关: %v", err)
	}
	if gwFail.calls.Load() != 0 {
		t.Fatalf("畅饮 ¥0 出酒不应调网关，实际 calls=%d", gwFail.calls.Load())
	}
	if err := pool.QueryRow(mgrCtx, `select gross_cents, amount_cents, promo_kind from keg_pours where payment_id=$1`, resFFPour.PaymentID).
		Scan(&grossCents, &amountCents, &promoKind); err != nil {
		t.Fatal(err)
	}
	if grossCents != 4500 || amountCents != 0 || promoKind != "free_flow" {
		t.Fatalf("畅饮 keg_pours 字段异常: gross=%d amount=%d promo_kind=%q", grossCents, amountCents, promoKind)
	}

	// 4. 常规散客结账（啤酒+零售）：调网关 1 次，keg_pours.promo_kind=''，且 retail_sales.payment_id 精确关联 payID
	ordReg, _ := EnsureOrder(mgrCtx, pool, "table-1")
	_ = AddBeerOrderItem(mgrCtx, pool, ordReg, kegID, 330)
	_ = AddRetailOrderItem(mgrCtx, pool, ordReg, retailID)
	gwReg := &countingGateway{}
	resReg, err := PayItemsWithOptions(mgrCtx, pool, gwReg, ordReg, unpaidIDs(t, pool, ordReg), PayOptions{Method: "qr"})
	if err != nil {
		t.Fatalf("常规结账失败: %v", err)
	}
	if gwReg.calls.Load() != 1 {
		t.Fatalf("外部实收>0 应调 1 次网关，实际 %d", gwReg.calls.Load())
	}
	if err := pool.QueryRow(mgrCtx, `select gross_cents, amount_cents, promo_kind from keg_pours where payment_id=$1`, resReg.PaymentID).
		Scan(&grossCents, &amountCents, &promoKind); err != nil {
		t.Fatal(err)
	}
	if grossCents != 4500 || amountCents != 4500 || promoKind != "" {
		t.Fatalf("常规 keg_pours 字段异常: gross=%d amount=%d promo_kind=%q", grossCents, amountCents, promoKind)
	}
	var linkedPayID int64
	if err := pool.QueryRow(mgrCtx, `select payment_id from retail_sales where payment_id=$1`, resReg.PaymentID).Scan(&linkedPayID); err != nil || linkedPayID != resReg.PaymentID {
		t.Fatalf("retail_sales.payment_id 应精确关联 %d，实际 %d err=%v", resReg.PaymentID, linkedPayID, err)
	}

	// 5. 零售库存不足必须在调用网关之前失败
	ordShort, _ := EnsureOrder(mgrCtx, pool, "table-2")
	_ = AddRetailOrderItem(mgrCtx, pool, ordShort, retailID)
	execSQL(t, pool, `update retail_items set stock=0 where id=$1`, retailID)
	gwShort := &countingGateway{}
	if _, err := PayItemsWithOptions(mgrCtx, pool, gwShort, ordShort, unpaidIDs(t, pool, ordShort), PayOptions{Method: "qr"}); err == nil {
		t.Fatal("零售库存不足应拒绝结账")
	}
	if gwShort.calls.Load() != 0 {
		t.Fatalf("库存不足应早于网关失败，实际网关被调 %d 次", gwShort.calls.Load())
	}
}

func TestWave3OncePerOrderSplitBillEnforcement(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	keg := seedKeg(t, pool, 4000)
	retail := seedRetail(t, pool, 3000, 1000, 10)
	ruleID, err := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name:         "每单限一次立减10元",
		Kind:         "fixed",
		FixedCents:   1000,
		Scope:        "all",
		AllowStaff:   true,
		OncePerOrder: true,
		Active:       true,
		SortOrder:    50,
	})
	if err != nil {
		t.Fatal(err)
	}

	orderID, _ := EnsureOrder(mgrCtx, pool, "bar-1")
	_ = AddOrderItem(mgrCtx, pool, orderID, "beer", keg, "IPA", 4000, 330)
	_ = AddOrderItem(mgrCtx, pool, orderID, "retail", retail, "薯片", 3000, 0)
	ids := unpaidIDs(t, pool, orderID)
	if len(ids) != 2 {
		t.Fatalf("want 2 lines, got %d", len(ids))
	}

	// 第 1 次拆单使用立减规则 -> 成功
	res1, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, orderID, []int64{ids[0]}, PayOptions{
		DiscountRuleID: &ruleID,
		Method:         "cash",
	})
	if err != nil {
		t.Fatalf("首次使用 OncePerOrder 规则应成功: %v", err)
	}
	if res1.DiscountCents != 1000 || res1.AmountCents != 3000 {
		t.Fatalf("res1 unexpected: %+v", res1)
	}

	// 第 2 次拆单：预览和结账均必须拦截同一 OncePerOrder 规则
	if _, _, err := PreviewCheckout(mgrCtx, pool, orderID, []int64{ids[1]}, PayOptions{
		DiscountRuleID: &ruleID,
		Method:         "cash",
	}); err == nil || !strings.Contains(err.Error(), "仅限使用一次") {
		t.Fatalf("拆单第2笔预览应拦截 OncePerOrder 规则，实际 err=%v", err)
	}
	if _, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, orderID, []int64{ids[1]}, PayOptions{
		DiscountRuleID: &ruleID,
		Method:         "cash",
	}); err == nil || !strings.Contains(err.Error(), "仅限使用一次") {
		t.Fatalf("拆单第2笔结账应拦截 OncePerOrder 规则，实际 err=%v", err)
	}

	// 第 1 笔退款冲正后，第 2 笔应恢复可用该规则
	if _, err := VoidPayment(mgrCtx, pool, res1.PaymentID, "重打拆单"); err != nil {
		t.Fatalf("退款冲正失败: %v", err)
	}
	res2, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, orderID, []int64{ids[1]}, PayOptions{
		DiscountRuleID: &ruleID,
		Method:         "cash",
	})
	if err != nil {
		t.Fatalf("首笔退款后应允许重新使用 OncePerOrder 规则: %v", err)
	}
	if res2.DiscountCents != 1000 || res2.AmountCents != 2000 {
		t.Fatalf("res2 unexpected: %+v", res2)
	}
}

func TestWave3VoidPaymentFullChainAndHTTP(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	// 1. 准备两桶酒（桶1 结账后结桶以验证 void_adjust 成本守恒，桶2 保持在售）与零售商品（售罄验证回补）
	var beer1, keg1, beer2, keg2 int64
	if err := pool.QueryRow(mgrCtx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('1', '厂牌A', '酒A', 5000, true) returning id`).Scan(&beer1); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(mgrCtx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 100000, now(), now()) returning id`, beer1).Scan(&keg1); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(mgrCtx, `insert into beers (no, brewery, name, price_330, on_screen)
		values ('2', '厂牌B', '酒B', 4000, true) returning id`).Scan(&beer2); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(mgrCtx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at)
		values ($1, 20000, 60000, now(), now()) returning id`, beer2).Scan(&keg2); err != nil {
		t.Fatal(err)
	}
	retailID := seedRetail(t, pool, 3000, 1000, 2)

	// 2. 准备会员：充值 10000 + 赠金 2000（本金比例 10000/12000）、月卡（31000分 / 31天 / 每日1杯）、积分 500
	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "全链路退单会员", "13800007301")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loyalty.RechargeMember(mgrCtx, pool, memberID, 10000, 2000, "qr", "充100送20", "rc-w3-void"); err != nil {
		t.Fatal(err)
	}
	passPlanID, err := loyalty.SavePassPlan(mgrCtx, pool, loyalty.PassPlan{
		Name: "退单测试31天月卡", PriceCents: 31000, DurationDays: 31, Scope: "beer",
		BenefitType: "free_quota", DailyLimit: 1, Active: true, SortOrder: 88,
	})
	if err != nil {
		t.Fatal(err)
	}
	passRes, err := loyalty.IssuePass(mgrCtx, pool, memberID, passPlanID, "cash", "办卡", "ps-w3-void")
	if err != nil {
		t.Fatal(err)
	}
	if err := loyalty.AdjustMemberPoints(mgrCtx, pool, memberID, 500, "初始积分"); err != nil {
		t.Fatal(err)
	}

	// 3. 下单：酒A 5000 + 酒B 4000 + 零售 2×3000 = 原价 15000
	// 结账使用：月卡免最高价酒A(5000，权责确认 1000) + 积分抵现(500分=500分) + 余额(剩 9500 全额由 12000 余额支付? 再加 1 份零售让外部也付钱!)
	execSQL(t, pool, `update retail_items set stock=3 where id=$1`, retailID)
	orderID, _ := EnsureOrder(mgrCtx, pool, "bar-1")
	_ = BindOrderMember(mgrCtx, pool, orderID, memberID)
	_ = AddBeerOrderItem(mgrCtx, pool, orderID, keg1, 330)  // 5000
	_ = AddBeerOrderItem(mgrCtx, pool, orderID, keg2, 330)  // 4000
	_ = AddRetailOrderItem(mgrCtx, pool, orderID, retailID) // 3000
	_ = AddRetailOrderItem(mgrCtx, pool, orderID, retailID) // 3000
	_ = AddRetailOrderItem(mgrCtx, pool, orderID, retailID) // 3000 -> total retail 9000, gross 18000
	ids := unpaidIDs(t, pool, orderID)

	// 默认积分配置（100分=¥1=100分，最多抵 50%）
	lcfg := settings.DefaultLoyaltyConfig()
	payRes, err := PayItemsWithOptions(mgrCtx, pool, ManualGateway{}, orderID, ids, PayOptions{
		MemberID:   &memberID,
		UsePass:    true,
		UsePoints:  true,
		UseBalance: true,
		Method:     "qr",
		LoyaltyCfg: &lcfg,
	})
	if err != nil {
		t.Fatalf("全链路结账失败: %v", err)
	}
	// 原价 18000 - 月卡 5000 - 积分 500 = 12500；余额 12000 扣完 + 外部 qr 补差 500
	if payRes.AmountCents != 12500 || payRes.BalancePaidCents != 12000 || payRes.ExternalPaidCents != 500 ||
		payRes.PassCupsUsed != 1 || payRes.PointsSpent != 500 || payRes.PointsEarned <= 0 {
		t.Fatalf("payRes 预期混合分账异常: %+v", payRes)
	}
	if got := qInt(t, pool, `select stock from retail_items where id=$1`, retailID); got != 0 {
		t.Fatalf("售罄后库存应为 0，实际 %d", got)
	}
	if got := qInt(t, pool, `select recognized_cents from member_passes where id=$1`, passRes.Pass.ID); got != 1000 {
		t.Fatalf("月卡核销 1 杯权责确认应为 1000，实际 %d", got)
	}

	// 结桶 keg1 以测试已结桶退款时的 void_adjust 成本守恒
	if err := inventory.UntapBeer(mgrCtx, pool, beer1); err != nil {
		t.Fatalf("UntapBeer 失败: %v", err)
	}

	// 4. 通过注册路由 POST /admin/records/payment/{id}/refund 触发全链路冲正
	bus := event.NewEventBus()
	var screenChanged int32
	bus.Subscribe(func(ev event.Event) {
		if ev.Type == event.EventScreenChanged {
			atomic.AddInt32(&screenChanged, 1)
		}
	}, event.EventScreenChanged)
	svc := NewService(pool, nil, bus, ManualGateway{}, NoopPrinter{})
	mux := http.NewServeMux()
	svc.RegisterRoutes(mux, ui.Guards{
		Any:  func(h http.HandlerFunc) http.HandlerFunc { return h },
		Auth: func(h http.HandlerFunc) http.HandlerFunc { return h },
		Boss: func(h http.HandlerFunc) http.HandlerFunc { return h },
	})

	refForm := url.Values{"note": {"客人退单全额冲正"}}
	req := httptest.NewRequest(http.MethodPost, "/admin/records/payment/"+strconv.FormatInt(payRes.PaymentID, 10)+"/refund",
		strings.NewReader(refForm.Encode())).WithContext(mgrCtx)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	wantLoc := "/admin/records/orders/" + strconv.FormatInt(orderID, 10)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != wantLoc {
		t.Fatalf("退款重定向不对: code=%d loc=%q want=%q", rec.Code, rec.Header().Get("Location"), wantLoc)
	}
	okMsg, errMsg := platform.ReadFlashCookies(rec.Result().Cookies())
	if errMsg != "" || !strings.Contains(okMsg, "已退款冲正") {
		t.Fatalf("退款 Flash 异常: msg=%q err=%q", okMsg, errMsg)
	}
	if atomic.LoadInt32(&screenChanged) != 1 {
		t.Fatalf("恢复酒桶/零售库存后应发布 1 次 EventScreenChanged，实际 %d", atomic.LoadInt32(&screenChanged))
	}

	// 5. 逐表校验全链路冲正一致性
	if got := qInt(t, pool, `select refunded_cents from payments where id=$1 and refunded_at is not null`, payRes.PaymentID); got != 12500 {
		t.Fatalf("payments.refunded_cents 应为 12500，实际 %d", got)
	}
	var prAmt, prBal, prPrin, prExt, prPts, prCups int
	if err := pool.QueryRow(mgrCtx, `select amount_cents, balance_refund_cents, principal_refund_cents,
		external_refund_cents, points_delta, pass_cups_restored
		from payment_refunds where payment_id=$1`, payRes.PaymentID).
		Scan(&prAmt, &prBal, &prPrin, &prExt, &prPts, &prCups); err != nil {
		t.Fatalf("payment_refunds 查询失败: %v", err)
	}
	if prAmt != 12500 || prBal != 12000 || prPrin != 10000 || prExt != 500 || prCups != 1 {
		t.Fatalf("payment_refunds 字段异常: amt=%d bal=%d prin=%d ext=%d pts=%d cups=%d", prAmt, prBal, prPrin, prExt, prPts, prCups)
	}

	// 桶装售出全作废 + 已结桶 keg1 写入正向 void_adjust 保持整桶总成本 = 100000 守恒
	if got := qInt(t, pool, `select count(*)::int from keg_pours where payment_id=$1 and voided_at is null`, payRes.PaymentID); got != 0 {
		t.Fatalf("冲正后不应残留未作废 keg_pours: %d", got)
	}
	if got := qInt(t, pool, `select count(*)::int from keg_cost_adjustments where keg_id=$1 and kind='void_adjust'`, keg1); got != 1 {
		t.Fatalf("已结桶退单应写入 1 条 void_adjust，实际 %d", got)
	}
	if got := qInt(t, pool, `select coalesce(sum(delta_cost_cents),0)::int from keg_cost_adjustments where keg_id=$1`, keg1); got != 100000 {
		t.Fatalf("已结桶全部出酒作废后，keg_cost_adjustments 合计应守恒为整桶成本 100000，实际 %d", got)
	}

	// 零售销售作废 + 库存回补 3 + 退货流水
	if got := qInt(t, pool, `select count(*)::int from retail_sales where payment_id=$1 and voided_at is not null`, payRes.PaymentID); got != 1 {
		t.Fatalf("retail_sales 应标记 voided_at: %d", got)
	}
	if got := qInt(t, pool, `select stock from retail_items where id=$1`, retailID); got != 3 {
		t.Fatalf("零售库存应完整回补至 3，实际 %d", got)
	}
	if got := qInt(t, pool, `select coalesce(sum(delta),0)::int from retail_moves where item_id=$1 and reason='退货'`, retailID); got != 3 {
		t.Fatalf("retail_moves 应有 +3 退货流水，实际 %d", got)
	}

	// 会员储值/本金/月卡/积分/累计消费/订单数全部还原
	var balAfter, prinAfter, ptsAfter, ordAfter int
	var spentAfter int64
	if err := pool.QueryRow(mgrCtx, `select balance_cents, principal_balance_cents, points, lifetime_spent_cents, lifetime_orders
		from members where id=$1`, memberID).Scan(&balAfter, &prinAfter, &ptsAfter, &spentAfter, &ordAfter); err != nil {
		t.Fatal(err)
	}
	if balAfter != 12000 || prinAfter != 10000 || ptsAfter != 500 || spentAfter != 0 || ordAfter != 0 {
		t.Fatalf("会员账户未完全还原: bal=%d prin=%d pts=%d spent=%d orders=%d", balAfter, prinAfter, ptsAfter, spentAfter, ordAfter)
	}
	if got := qInt(t, pool, `select used_total from member_passes where id=$1`, passRes.Pass.ID); got != 0 {
		t.Fatalf("月卡 used_total 应回退至 0，实际 %d", got)
	}
	if got := qInt(t, pool, `select recognized_cents from member_passes where id=$1`, passRes.Pass.ID); got != 0 {
		t.Fatalf("月卡 recognized_cents 应回退至 0，实际 %d", got)
	}
	if got := qInt(t, pool, `select count(*)::int from member_pass_usages where payment_id=$1 and voided_at is null`, payRes.PaymentID); got != 0 {
		t.Fatalf("月卡核销记录应全部标为 voided_at: %d", got)
	}
	if got := qInt(t, pool, `select count(*)::int from operation_events where kind=$1`, platform.OpPaymentRefund); got != 1 {
		t.Fatalf("应记录 1 条 OpPaymentRefund 营运流水，实际 %d", got)
	}

	// 6. 重复冲正必须幂等拦截且不二次退钱
	if _, err := VoidPayment(mgrCtx, pool, payRes.PaymentID, "重复退款"); err == nil || !strings.Contains(err.Error(), "已经退款冲正") {
		t.Fatalf("重复退款应被幂等拦截，实际 err=%v", err)
	}
	if got := qInt(t, pool, `select balance_cents from members where id=$1`, memberID); got != 12000 {
		t.Fatalf("重复退款拦截后余额不应变动: %d", got)
	}

	// 7. 退畅饮开通收费单：同时终止活跃畅饮会话并关闭空台位
	ffRuleID, _ := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name: "可退畅饮", Kind: "free_flow", FixedCents: 12000, AllowStaff: true, Active: true, SortOrder: 89,
	})
	ordFF, _ := EnsureOrder(mgrCtx, pool, "bar-2")
	ffRes, err := StartOrderFreeFlow(mgrCtx, pool, ManualGateway{}, ordFF, ffRuleID, FreeFlowStartOptions{
		Method: "cash", ActorRole: ui.RoleManager,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VoidPayment(mgrCtx, pool, ffRes.PaymentID, "开错台位退畅饮"); err != nil {
		t.Fatalf("退畅饮收费单失败: %v", err)
	}
	var ffSt string
	if err := pool.QueryRow(mgrCtx, `select status from order_free_flows where id=$1`, *ffRes.FreeFlowID).Scan(&ffSt); err != nil || ffSt != "ended" {
		t.Fatalf("退畅饮后畅饮会话应立即 ended，实际 %q err=%v", ffSt, err)
	}
	ovFF, _ := LoadOrder(mgrCtx, pool, ordFF)
	if !ovFF.Closed {
		t.Fatal("退畅饮且无未结项时应关闭该台位账单")
	}
}

func TestWave3QuickSetupMemberIdempotentReplay(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	plans, err := loyalty.ListPassPlans(mgrCtx, pool, true)
	if err != nil || len(plans) == 0 {
		t.Fatal(err)
	}
	orderID, err := EnsureOrder(mgrCtx, pool, "bar-1")
	if err != nil {
		t.Fatal(err)
	}

	bus := event.NewEventBus()
	var rcEvs, passEvs atomic.Int32
	bus.Subscribe(func(ev event.Event) { rcEvs.Add(1) }, event.EventMemberRecharged)
	bus.Subscribe(func(ev event.Event) { passEvs.Add(1) }, event.EventPassPurchased)

	svc := NewService(pool, nil, bus, ManualGateway{}, NoopPrinter{})
	svc.SetSettingsStore(settings.NewSettingsStore(pool, "PourOps"))

	postQuick := func(phone, idem string) *httptest.ResponseRecorder {
		form := url.Values{
			"name":                  {"断网重放会员"},
			"phone":                 {phone},
			"recharge_pay_amount":   {"200"},
			"recharge_bonus_amount": {"20"},
			"recharge_method":       {"qr"},
			"pass_plan_id":          {strconv.FormatInt(plans[0].ID, 10)},
			"pass_method":           {"cash"},
			"order_id":              {strconv.FormatInt(orderID, 10)},
			"idempotency_key":       {idem},
		}
		req := httptest.NewRequest(http.MethodPost, "/pos/members/quick", strings.NewReader(form.Encode())).WithContext(mgrCtx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		svc.PosMemberQuickCreate(rec, req)
		return rec
	}

	// 1. 首次快捷建档 + 充值 + 办卡成功
	rec1 := postQuick("13800007401", "qs-replay-key-1")
	if rec1.Code != http.StatusOK {
		t.Fatalf("首次快捷建档失败: %d %s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		Member   *memberDTO `json:"member"`
		Replayed bool       `json:"replayed"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil || resp1.Member == nil || resp1.Replayed {
		t.Fatalf("首次响应异常: body=%s err=%v", rec1.Body.String(), err)
	}

	// 2. 模拟前端断网后携带相同 idempotency_key 重试（带横杠格式手机号）：必须返回 200 + Replayed=true + 完整快照，不重复记账不重发事件
	rec2 := postQuick("138-0000-7401", "qs-replay-key-1")
	if rec2.Code != http.StatusOK {
		t.Fatalf("同幂等键重试不应 400 报错，实际 %d %s", rec2.Code, rec2.Body.String())
	}
	var resp2 struct {
		Member   *memberDTO `json:"member"`
		Replayed bool       `json:"replayed"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil || resp2.Member == nil || !resp2.Replayed {
		t.Fatalf("重放响应异常: body=%s err=%v", rec2.Body.String(), err)
	}
	if resp2.Member.ID != resp1.Member.ID || resp2.Member.BalanceCents != 22000 || resp2.Member.ActivePass == nil {
		t.Fatalf("重放返回会员快照不完整: %+v", resp2.Member)
	}
	if got := qInt(t, pool, `select count(*)::int from member_balance_txns where member_id=$1`, resp1.Member.ID); got != 2 {
		t.Fatalf("重放不应重复写入充值流水: %d", got)
	}
	if got := qInt(t, pool, `select count(*)::int from member_passes where member_id=$1`, resp1.Member.ID); got != 1 {
		t.Fatalf("重放不应重复发卡: %d", got)
	}
	if rcEvs.Load() != 1 || passEvs.Load() != 1 {
		t.Fatalf("重放不应重发事件: rc=%d pass=%d", rcEvs.Load(), passEvs.Load())
	}

	// 3. 换一个新的 idempotency_key 撞同一个手机号 -> 必须拒绝（防误复用已有会员）
	recOther := postQuick("13800007401", "qs-different-key")
	if recOther.Code != http.StatusBadRequest {
		t.Fatalf("不同幂等键撞重复手机号应返回 400，实际 %d %s", recOther.Code, recOther.Body.String())
	}
}

func TestWave3ShrinkFixedSpotsCheckTx(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	store := settings.NewSettingsStore(pool, "PourOps")
	store.SetSpotsShrinkChecker(ShrinkFixedSpotsCheckTx)
	if err := store.Refresh(mgrCtx); err != nil {
		t.Fatal(err)
	}

	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "绑台会员", "13800007501")
	if err != nil {
		t.Fatal(err)
	}
	ffRuleID, err := loyalty.SaveDiscountRule(mgrCtx, pool, loyalty.DiscountRule{
		Name: "缩容校验畅饮", Kind: "free_flow", FixedCents: 10000, AllowStaff: true, Active: true, SortOrder: 85,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. bar-3 有活跃未过期畅饮 -> 缩容 bar_count=2 必须被拦截
	ordBar3, _ := EnsureOrder(mgrCtx, pool, "bar-3")
	if _, err := StartOrderFreeFlow(mgrCtx, pool, ManualGateway{}, ordBar3, ffRuleID, FreeFlowStartOptions{
		Method: "cash", ActorRole: ui.RoleManager,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSpots(mgrCtx, 2, 4); err == nil || !strings.Contains(err.Error(), "畅饮") {
		t.Fatalf("未过期畅饮台位应阻止缩容，实际 err=%v", err)
	}

	// 2. bar-3 畅饮过期且无未付项 -> 缩容应复用 POS 自动结清到期畅饮并记录 OpFreeFlowEnd，随后成功缩容
	execSQL(t, pool, `update order_free_flows set started_at = now() - interval '25 hours', expires_at = now() - interval '1 minute' where order_id=$1`, ordBar3)
	if _, err := store.SaveSpots(mgrCtx, 2, 4); err != nil {
		t.Fatalf("过期空畅饮台位应允许自动关单并缩容，实际 err=%v", err)
	}
	ov3, _ := LoadOrder(mgrCtx, pool, ordBar3)
	if !ov3.Closed {
		t.Fatal("缩容后过期畅饮旧单应已关闭")
	}
	if got := qInt(t, pool, `select count(*)::int from operation_events where kind=$1`, platform.OpFreeFlowEnd); got != 1 {
		t.Fatalf("缩容复用 expireFreeFlowTx 应记录 1 条 OpFreeFlowEnd，实际 %d", got)
	}

	// 3. bar-2 仅绑定会员（无商品无付款）-> 缩容 bar_count=1 必须安全拦截且不硬删该订单
	ordBar2, _ := EnsureOrder(mgrCtx, pool, "bar-2")
	if err := BindOrderMember(mgrCtx, pool, ordBar2, memberID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSpots(mgrCtx, 1, 4); err == nil || !strings.Contains(err.Error(), "已绑定会员") {
		t.Fatalf("已绑定会员空单应拦截缩容，实际 err=%v", err)
	}
	if got := qInt(t, pool, `select count(*)::int from orders where id=$1 and closed_at is null`, ordBar2); got != 1 {
		t.Fatal("已绑定会员的空单绝不能被硬删")
	}

	// 4. table-4 纯无关联空单 -> 缩容 table_count=3 自动清理该空单并成功
	ordTable4, _ := EnsureOrder(mgrCtx, pool, "table-4")
	if _, err := store.SaveSpots(mgrCtx, 2, 3); err != nil {
		t.Fatalf("无关联纯空单应可自动清理并缩容，实际 err=%v", err)
	}
	if got := qInt(t, pool, `select count(*)::int from orders where id=$1`, ordTable4); got != 0 {
		t.Fatalf("纯空单应被清理删除，实际 count=%d", got)
	}

	// 5. table-3 有未结商品 -> 缩容 table_count=2 必须拦截
	ordTable3, _ := EnsureOrder(mgrCtx, pool, "table-3")
	retailID := seedRetail(t, pool, 2000, 500, 5)
	_ = AddRetailOrderItem(mgrCtx, pool, ordTable3, retailID)
	if _, err := store.SaveSpots(mgrCtx, 2, 2); err == nil || !strings.Contains(err.Error(), "未结账单") {
		t.Fatalf("有未结商品的台位应拦截缩容，实际 err=%v", err)
	}
}

func TestWave3StaffAntiOracleRateLimitAndBindAudit(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	staffCtx := platform.WithActorRole(platform.WithActor(context.Background(), "staff_rl"), ui.RoleStaff)
	mgrCtx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	memberID, err := loyalty.QuickCreateMember(mgrCtx, pool, "防枚举测试", "13812349876")
	if err != nil {
		t.Fatal(err)
	}
	var memberNo string
	if err := pool.QueryRow(mgrCtx, `select member_no from members where id=$1`, memberID).Scan(&memberNo); err != nil {
		t.Fatal(err)
	}

	svc := NewService(pool, nil, nil, ManualGateway{}, NoopPrinter{})
	search := func(ctx context.Context, q string) (*httptest.ResponseRecorder, int) {
		req := httptest.NewRequest(http.MethodGet, "/pos/members/search?q="+url.QueryEscape(q), nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		svc.PosMemberSearch(rec, req)
		var body struct {
			Members []memberDTO `json:"members"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec, len(body.Members)
	}

	// 1. staff 防 Oracle：手机号前缀/子串、姓名、卡号前缀一律返回 0，杜绝 40 次还原明文手机号
	for _, blocked := range []string{"1381", "13812", "1234", "防枚举", "M000"} {
		rec, n := search(staffCtx, blocked)
		if rec.Code != http.StatusOK || n != 0 {
			t.Fatalf("staff 查询 %q 不应命中任何记录（防 Oracle），实际 code=%d count=%d", blocked, rec.Code, n)
		}
	}
	// 精确后 4 位、完整手机号、精确卡号可正常命中且脱敏
	for _, allowed := range []string{"9876", "13812349876", strings.ToLower(memberNo)} {
		rec, n := search(staffCtx, allowed)
		if rec.Code != http.StatusOK || n != 1 || strings.Contains(rec.Body.String(), "13812349876") {
			t.Fatalf("staff 查询 %q 应命中 1 条脱敏记录，实际 code=%d count=%d body=%s", allowed, rec.Code, n, rec.Body.String())
		}
	}

	// 2. staff 检索限频（60 次/分）：前面已调 8 次，继续补齐到第 60 次均 200，第 61 次必须 429
	for i := 8; i < 60; i++ {
		rec, _ := search(staffCtx, "9876")
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次检索应在限频内返回 200，实际 %d", i+1, rec.Code)
		}
	}
	recLimited, _ := search(staffCtx, "9876")
	if recLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("第 61 次检索应触发 429 限频，实际 %d body=%s", recLimited.Code, recLimited.Body.String())
	}

	// 3. PosBindOrderMember 记录 OpOrderBindMember 营运流水 + 30 次/分限频
	orderID, _ := EnsureOrder(staffCtx, pool, "bar-1")
	bind := func(mid int64) *httptest.ResponseRecorder {
		form := url.Values{"member_id": {strconv.FormatInt(mid, 10)}}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode())).WithContext(staffCtx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.SetPathValue("id", strconv.FormatInt(orderID, 10))
		rec := httptest.NewRecorder()
		svc.PosBindOrderMember(rec, req)
		return rec
	}
	if rec := bind(memberID); rec.Code != http.StatusOK {
		t.Fatalf("首次绑定应 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := bind(0); rec.Code != http.StatusOK {
		t.Fatalf("解绑应 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if got := qInt(t, pool, `select count(*)::int from operation_events where kind=$1 and actor='staff_rl'`, platform.OpOrderBindMember); got != 2 {
		t.Fatalf("绑定与解绑应写入 2 条 OpOrderBindMember 流水，实际 %d", got)
	}
	for i := 2; i < 30; i++ {
		if rec := bind(memberID); rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次绑定应在限频内，实际 %d", i+1, rec.Code)
		}
	}
	if rec := bind(memberID); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("第 31 次绑定应触发 429 限频，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestWave3ListPosBeersNumericSortFilterAndNoStackExpiredFreeFlow(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "mgr1"), ui.RoleManager)

	insertBeer := func(no, name string, onScreen, archived bool) int64 {
		var id int64
		if err := pool.QueryRow(ctx, `insert into beers (no, brewery, name, price_330, on_screen, archived_at)
			values ($1, '酒厂', $2, 4000, $3, case when $4 then now() else null end) returning id`,
			no, name, onScreen, archived).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	b10 := insertBeer("10", "十号酒", true, false)
	b2 := insertBeer("2", "二号酒", true, false)
	b1 := insertBeer("1", "一号酒", true, false)
	_ = insertBeer("3", "未上屏退市酒", false, false)
	_ = insertBeer("4", "已归档酒", true, true)
	bA := insertBeer("A1", "字母头酒", true, false)
	for _, bid := range []int64{b10, b2, b1, bA} {
		execSQL(t, pool, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at) values ($1, 20000, 10000, now(), now())`, bid)
	}

	beers, err := ListPosBeers(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	gotNos := make([]string, len(beers))
	for i, b := range beers {
		gotNos[i] = b.No
	}
	wantNos := []string{"1", "2", "10", "A1"}
	if strings.Join(gotNos, ",") != strings.Join(wantNos, ",") {
		t.Fatalf("ListPosBeers 排序/过滤不对: got=%v want=%v", gotNos, wantNos)
	}

	// 同一 order_id 上若已存在过期畅饮会话，拒绝叠开新畅饮
	ffRuleID, _ := loyalty.SaveDiscountRule(ctx, pool, loyalty.DiscountRule{
		Name: "禁叠开畅饮", Kind: "free_flow", FixedCents: 10000, AllowStaff: true, Active: true, SortOrder: 86,
	})
	orderID, _ := EnsureOrder(ctx, pool, "bar-1")
	if _, err := StartOrderFreeFlow(ctx, pool, ManualGateway{}, orderID, ffRuleID, FreeFlowStartOptions{
		Method: "cash", ActorRole: ui.RoleManager,
	}); err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `update order_free_flows set started_at = now() - interval '25 hours', expires_at = now() - interval '1 minute' where order_id=$1`, orderID)

	if _, err := StartOrderFreeFlow(ctx, pool, ManualGateway{}, orderID, ffRuleID, FreeFlowStartOptions{
		Method: "cash", ActorRole: ui.RoleManager,
	}); err == nil || !strings.Contains(err.Error(), "结清旧单") {
		t.Fatalf("过期畅饮旧单上叠开新畅饮必须拒绝并提示先结清旧单，实际 err=%v", err)
	}
}

func TestWave3AfterPayEffectsSurvivesCanceledRequestContext(t *testing.T) {
	parentCtx, cancel := context.WithCancel(platform.WithActor(context.Background(), "staff_drop"))
	cancel() // 模拟客户端提交后弱网立即断连

	printer := &ctxCapturingPrinter{}
	bus := event.NewEventBus()
	var evActor string
	var evCount atomic.Int32
	bus.Subscribe(func(ev event.Event) {
		evActor = ev.Actor
		evCount.Add(1)
	}, event.EventOrderPaid)

	svc := NewService(nil, nil, bus, ManualGateway{}, printer)
	svc.afterPayEffects(parentCtx, PayResult{
		PaymentID:   99,
		OrderID:     10,
		Spot:        "bar-1",
		SpotLabel:   "吧台 1",
		AmountCents: 4000,
		ItemsCount:  1,
	})

	printer.mu.Lock()
	defer printer.mu.Unlock()
	if !printer.called || printer.ctxErr != nil || !printer.hasDead || printer.actor != "staff_drop" {
		t.Fatalf("afterPayEffects 打印上下文应脱离取消且带超时与操作人: called=%v ctxErr=%v hasDead=%v actor=%q",
			printer.called, printer.ctxErr, printer.hasDead, printer.actor)
	}
	if evCount.Load() != 1 || evActor != "staff_drop" {
		t.Fatalf("afterPayEffects 应正常发布事件并保留 actor: count=%d actor=%q", evCount.Load(), evActor)
	}
}
