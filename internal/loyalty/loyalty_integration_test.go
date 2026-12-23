package loyalty

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/migrations"
)

func TestMemberLifecycleRechargePassAndRenewal(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	// 1. 建档自动生成卡号，重复手机号拦截
	mID, err := QuickCreateMember(ctx, pool, "阿杰", "139-0013-9000")
	if err != nil {
		t.Fatalf("QuickCreateMember: %v", err)
	}
	if _, err := QuickCreateMember(ctx, pool, "重复号", "13900139000"); err == nil {
		t.Fatal("重复手机号应被拒绝")
	}

	detail, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Member.Phone != "13900139000" || !strings.HasPrefix(detail.Member.MemberNo, "M") || detail.Member.TierName != "普通会员" {
		t.Fatalf("unexpected member detail: %+v", detail.Member)
	}

	// 2. 充值 + 赠金 + 幂等重放
	rec, err := RechargeMember(ctx, pool, mID, 50000, 5000, "qr", "首充", "rc-idem-1")
	if err != nil {
		t.Fatalf("RechargeMember: %v", err)
	}
	if rec.BalanceAfterCents != 55000 || rec.Replayed {
		t.Fatalf("rec = %+v", rec)
	}
	recReplay, err := RechargeMember(ctx, pool, mID, 50000, 5000, "qr", "首充", "rc-idem-1")
	if err != nil || !recReplay.Replayed || recReplay.BalanceAfterCents != 55000 {
		t.Fatalf("recharge replay = %+v err=%v", recReplay, err)
	}

	// 3. 人工调账校验（无备注失败、负超扣失败、正常调账记账）
	if err := AdjustMemberBalance(ctx, pool, mID, -1000, ""); err == nil {
		t.Fatal("调账无备注应拒绝")
	}
	if err := AdjustMemberBalance(ctx, pool, mID, -999999, "超扣"); err == nil {
		t.Fatal("余额调负应拒绝")
	}
	if err := AdjustMemberPoints(ctx, pool, mID, 200, "老客赠分"); err != nil {
		t.Fatalf("AdjustMemberPoints: %v", err)
	}

	// 4. 办理默认 31 天月卡（扣储值余额），并测试同方案续费顺延
	plans, err := ListPassPlans(ctx, pool, true)
	if err != nil || len(plans) == 0 {
		t.Fatalf("默认 31 天月卡方案未初始化: %v len=%d", err, len(plans))
	}
	plan := plans[0]
	if plan.DurationDays != 31 || plan.DailyLimit != 1 {
		t.Fatalf("默认月卡方案参数不对: %+v", plan)
	}

	p1, err := IssuePass(ctx, pool, mID, plan.ID, "balance", "余额开卡", "ps-1")
	if err != nil {
		t.Fatalf("IssuePass balance: %v", err)
	}
	if p1.Renewed || p1.Pass.Status != "active" {
		t.Fatalf("p1 = %+v", p1)
	}
	p1Replay, err := IssuePass(ctx, pool, mID, plan.ID, "balance", "余额开卡", "ps-1")
	if err != nil || !p1Replay.Replayed || p1Replay.Pass.ID != p1.Pass.ID {
		t.Fatalf("IssuePass replay = %+v err=%v", p1Replay, err)
	}

	// 顺延续费 31 天（cash 支付）
	p2, err := IssuePass(ctx, pool, mID, plan.ID, "cash", "续费", "ps-2")
	if err != nil {
		t.Fatalf("IssuePass renew: %v", err)
	}
	if !p2.Renewed || !p2.Pass.StartsAt.Equal(p1.Pass.ExpiresAt) || !p2.Pass.ExpiresAt.Equal(p1.Pass.ExpiresAt.AddDate(0, 0, 31)) {
		t.Fatalf("续费起始和结束时间应紧接上一张: p1.Exp=%v p2=%+v", p1.Pass.ExpiresAt, p2.Pass)
	}

	// 5. 营业日 07:00 计次验证与作废
	if err := RevokePass(ctx, pool, mID, p2.Pass.ID, "退卡"); err != nil {
		t.Fatalf("RevokePass: %v", err)
	}
	snap, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	if snap.BalanceCents != 55000-plan.PriceCents || snap.Points != 200 || snap.ActivePass == nil || snap.ActivePass.ID != p1.Pass.ID {
		t.Fatalf("snap mismatch: %+v", snap)
	}
}

func postForm(handler http.HandlerFunc, ctx context.Context, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode())).WithContext(ctx)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestDiscountRuleSaveCompAndInactiveCreation(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")
	svc := NewService(pool, nil, nil, nil)

	rules, err := ListDiscountRules(ctx, pool, false)
	if err != nil {
		t.Fatalf("ListDiscountRules 失败: %v", err)
	}
	var compRule DiscountRule
	for _, r := range rules {
		if r.Name == "老板请客免单" {
			compRule = r
			break
		}
	}
	if compRule.ID == 0 || compRule.Kind != "comp" {
		t.Fatalf("未找到默认初始化的 comp 规则「老板请客免单」: rules=%+v", rules)
	}

	// 1. 编辑并保存默认 comp 规则（表单携带 discount_fold=0）应正常落库
	editForm := url.Values{
		"id":             {strconv.FormatInt(compRule.ID, 10)},
		"name":           {"老板请客免单"},
		"kind":           {"comp"},
		"discount_fold":  {"0"},
		"fixed_amount":   {"0"},
		"min_amount":     {"0"},
		"round_unit":     {"1"},
		"max_unit":       {"0"},
		"scope":          {"retail"},
		"sort_order":     {"55"},
		"active_present": {"1"},
		"active":         {"1"},
	}
	rec := postForm(svc.DiscountRuleSave, ctx, "/admin/discounts/rules", editForm)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/discounts" {
		t.Fatalf("保存 comp 规则响应异常: code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	msg, errMsg := platform.ReadFlashCookies(rec.Result().Cookies())
	if errMsg != "" || msg == "" {
		t.Fatalf("保存 comp 规则不应返回错误: msg=%q err=%q", msg, errMsg)
	}
	updated, err := GetDiscountRule(ctx, pool, compRule.ID)
	if err != nil {
		t.Fatalf("GetDiscountRule(%d) 失败: %v", compRule.ID, err)
	}
	if updated.Kind != "comp" || updated.DiscountBPS != 0 || updated.Scope != "retail" || updated.SortOrder != 55 || !updated.Active {
		t.Fatalf("comp 规则更新结果不符: %+v", updated)
	}

	// 2. 新建规则时携带 active_present=1 且未勾选 active，应落库为 Active=false
	inactiveForm := url.Values{
		"name":           {"测试停用九折"},
		"kind":           {"percent"},
		"discount_fold":  {"9"},
		"scope":          {"all"},
		"active_present": {"1"},
	}
	rec2 := postForm(svc.DiscountRuleSave, ctx, "/admin/discounts/rules", inactiveForm)
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("新建停用规则状态码 = %d, 期望 %d", rec2.Code, http.StatusSeeOther)
	}
	msg2, errMsg2 := platform.ReadFlashCookies(rec2.Result().Cookies())
	if errMsg2 != "" || msg2 == "" {
		t.Fatalf("新建停用规则不应报错: msg=%q err=%q", msg2, errMsg2)
	}
	allRules, err := ListDiscountRules(ctx, pool, false)
	if err != nil {
		t.Fatalf("ListDiscountRules(创建后) 失败: %v", err)
	}
	var created *DiscountRule
	for i := range allRules {
		if allRules[i].Name == "测试停用九折" {
			created = &allRules[i]
			break
		}
	}
	if created == nil {
		t.Fatalf("未找到新建规则「测试停用九折」")
	}
	if created.Active || created.DiscountBPS != 9000 {
		t.Fatalf("新建规则状态不符: active=%v bps=%d, 期望 active=false bps=9000", created.Active, created.DiscountBPS)
	}
}

func TestDeleteDiscountRuleBlocksReferenced(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	payRuleID, err := SaveDiscountRule(ctx, pool, DiscountRule{
		Name:        "测试支付关联折扣",
		Kind:        "percent",
		DiscountBPS: 9000,
		Scope:       "all",
		Active:      true,
	})
	if err != nil {
		t.Fatalf("创建支付关联规则失败: %v", err)
	}
	ffRuleID, err := SaveDiscountRule(ctx, pool, DiscountRule{
		Name:       "测试畅饮关联规则",
		Kind:       "free_flow",
		FixedCents: 12800,
		Scope:      "beer",
		Active:     true,
	})
	if err != nil {
		t.Fatalf("创建畅饮关联规则失败: %v", err)
	}
	unusedRuleID, err := SaveDiscountRule(ctx, pool, DiscountRule{
		Name:       "测试未引用立减",
		Kind:       "fixed",
		FixedCents: 500,
		Scope:      "all",
		Active:     true,
	})
	if err != nil {
		t.Fatalf("创建未引用规则失败: %v", err)
	}

	var orderID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('bar-1') returning id`).Scan(&orderID); err != nil {
		t.Fatalf("插入测试订单失败: %v", err)
	}
	if _, err := pool.Exec(ctx, `insert into payments (order_id, amount_cents, items_count, method, discount_rule_id)
		values ($1, 1000, 1, 'qr', $2)`, orderID, payRuleID); err != nil {
		t.Fatalf("插入测试支付记录失败: %v", err)
	}
	now := time.Now()
	if _, err := pool.Exec(ctx, `insert into order_free_flows
		(order_id, discount_rule_id, rule_name, unit_price_cents, headcount, total_paid_cents, started_at, expires_at)
		values ($1, $2, '测试畅饮关联规则', 12800, 1, 12800, $3, $4)`,
		orderID, ffRuleID, now, now.Add(4*time.Hour)); err != nil {
		t.Fatalf("插入测试畅饮会话失败: %v", err)
	}

	// 1. 被 payments 引用的规则禁止删除，并返回 UserErr
	err = DeleteDiscountRule(ctx, pool, payRuleID)
	if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("被 payments 引用的规则应返回 UserErr，实际 err=%v", err)
	}
	if _, err := GetDiscountRule(ctx, pool, payRuleID); err != nil {
		t.Fatalf("被拦截删除的支付规则不应消失: %v", err)
	}

	// 2. 被 order_free_flows 引用的规则禁止删除，并返回 UserErr
	err = DeleteDiscountRule(ctx, pool, ffRuleID)
	if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("被 order_free_flows 引用的规则应返回 UserErr，实际 err=%v", err)
	}
	if _, err := GetDiscountRule(ctx, pool, ffRuleID); err != nil {
		t.Fatalf("被拦截删除的畅饮规则不应消失: %v", err)
	}

	// 3. 未被任何记录引用的规则允许正常删除
	if err := DeleteDiscountRule(ctx, pool, unusedRuleID); err != nil {
		t.Fatalf("未引用规则应允许删除，实际 err=%v", err)
	}
	if _, err := GetDiscountRule(ctx, pool, unusedRuleID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("已删除规则应查不到，实际 err=%v", err)
	}
}

func TestResolveNextTierPreservesManualVIP(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	tiers, err := ListTiers(ctx, pool, true)
	if err != nil {
		t.Fatalf("ListTiers 失败: %v", err)
	}
	var normalTierID, regularTierID int64
	for _, tr := range tiers {
		switch {
		case tr.MinSpentCents == 0 && tr.DiscountBPS == 10000:
			normalTierID = tr.ID
		case tr.MinSpentCents == 100000 && tr.DiscountBPS == 9500:
			regularTierID = tr.ID
		}
	}
	if normalTierID == 0 || regularTierID == 0 {
		t.Fatalf("未找到默认普通/常客等级: tiers=%+v", tiers)
	}

	vipTierID, err := SaveTier(ctx, pool, Tier{
		Name:          "手工高折VIP",
		SortOrder:     1,
		MinSpentCents: 0,
		DiscountBPS:   8000,
		ApplyScope:    "all",
		PointsRateBPS: 20000,
		Active:        true,
	})
	if err != nil {
		t.Fatalf("创建手工 VIP 等级失败: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin 失败: %v", err)
	}
	defer tx.Rollback(ctx)

	// 1. 手工 VIP（min_spent=0, 8折）累计消费越过常客门槛（100000, 95折）与黑金门槛（300000, 9折）时，必须保留原 VIP
	gotVIP, err := resolveNextTierTx(ctx, tx, &vipTierID, 150000)
	if err != nil {
		t.Fatalf("resolveNextTierTx(VIP, 150000) 失败: %v", err)
	}
	if gotVIP == nil || *gotVIP != vipTierID {
		t.Fatalf("手工高折 VIP 不应被降级: got=%v, 期望 %d", gotVIP, vipTierID)
	}
	gotVIPHigh, err := resolveNextTierTx(ctx, tx, &vipTierID, 350000)
	if err != nil {
		t.Fatalf("resolveNextTierTx(VIP, 350000) 失败: %v", err)
	}
	if gotVIPHigh == nil || *gotVIPHigh != vipTierID {
		t.Fatalf("手工 8 折 VIP 越过 9 折等级仍应保留原 VIP: got=%v, 期望 %d", gotVIPHigh, vipTierID)
	}

	// 2. 普通会员（10000 无折扣）越过常客门槛后，应正常升档至 95 折常客会员
	gotNormal, err := resolveNextTierTx(ctx, tx, &normalTierID, 150000)
	if err != nil {
		t.Fatalf("resolveNextTierTx(普通, 150000) 失败: %v", err)
	}
	if gotNormal == nil || *gotNormal != regularTierID {
		t.Fatalf("普通会员跨门槛后应升档至常客会员(%d), 实际 got=%v", regularTierID, gotNormal)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback 失败: %v", err)
	}

	// 3. 端到端走 ApplyCheckoutTx 验证两类会员的 tier_id 落库结果
	vipMemberID, err := SaveMember(ctx, pool, Member{
		Name:   "手工VIP老客",
		Phone:  "13600136001",
		TierID: &vipTierID,
		Active: true,
	})
	if err != nil {
		t.Fatalf("创建 VIP 会员失败: %v", err)
	}
	normalMemberID, err := SaveMember(ctx, pool, Member{
		Name:   "普通升级客",
		Phone:  "13600136002",
		TierID: &normalTierID,
		Active: true,
	})
	if err != nil {
		t.Fatalf("创建普通会员失败: %v", err)
	}

	now := time.Now()
	for _, mid := range []int64{vipMemberID, normalMemberID} {
		applyTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin ApplyCheckoutTx 失败: %v", err)
		}
		snap, err := LoadCheckoutMemberSnapshot(ctx, applyTx, mid, 0, now, true)
		if err != nil {
			_ = applyTx.Rollback(ctx)
			t.Fatalf("LoadCheckoutMemberSnapshot(%d) 失败: %v", mid, err)
		}
		if err := ApplyCheckoutTx(ctx, applyTx, CheckoutApplyRequest{
			SpotLabel: "吧台 1",
			Member:    snap,
			Pricing: PricingResult{
				AmountCents:        150000,
				LifetimeSpentDelta: 150000,
			},
			Now: now,
		}); err != nil {
			_ = applyTx.Rollback(ctx)
			t.Fatalf("ApplyCheckoutTx(%d) 失败: %v", mid, err)
		}
		if err := applyTx.Commit(ctx); err != nil {
			t.Fatalf("Commit(%d) 失败: %v", mid, err)
		}
	}

	vipDetail, err := GetMemberDetail(ctx, pool, vipMemberID)
	if err != nil {
		t.Fatalf("GetMemberDetail(VIP) 失败: %v", err)
	}
	if vipDetail.Member.TierIDVal() != vipTierID {
		t.Fatalf("结账后手工 VIP 等级被误覆盖: got=%d, 期望 %d", vipDetail.Member.TierIDVal(), vipTierID)
	}
	normalDetail, err := GetMemberDetail(ctx, pool, normalMemberID)
	if err != nil {
		t.Fatalf("GetMemberDetail(普通) 失败: %v", err)
	}
	if normalDetail.Member.TierIDVal() != regularTierID {
		t.Fatalf("结账后普通会员未自动升档至常客(%d): got=%d", regularTierID, normalDetail.Member.TierIDVal())
	}
}

func TestExhaustedTotalLimitPassRepurchaseAndSelection(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	planID, err := SavePassPlan(ctx, pool, PassPlan{
		Name:         "单杯限次卡",
		PriceCents:   3800,
		DurationDays: 31,
		Scope:        "beer",
		BenefitType:  "free_quota",
		DailyLimit:   1,
		TotalLimit:   1,
		CapMode:      "pay_diff",
		DiscountBPS:  10000,
		Active:       true,
	})
	if err != nil {
		t.Fatalf("SavePassPlan 失败: %v", err)
	}
	mID, err := QuickCreateMember(ctx, pool, "次卡复购测试", "13800138004")
	if err != nil {
		t.Fatalf("QuickCreateMember 失败: %v", err)
	}

	p1, err := IssuePass(ctx, pool, mID, planID, "qr", "首购次卡", "exhaust-1")
	if err != nil {
		t.Fatalf("首次发卡失败: %v", err)
	}

	// 通过真实结账事务核销掉全部 1 次总限额，使 p1 进入 total_limit 已耗尽状态
	var orderID, paymentID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot, member_id) values ('bar-2', $1) returning id`, mID).Scan(&orderID); err != nil {
		t.Fatalf("插入测试订单失败: %v", err)
	}
	if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id, member_pass_id)
		values ($1, 0, 1, 'qr', $2, $3) returning id`, orderID, mID, p1.Pass.ID).Scan(&paymentID); err != nil {
		t.Fatalf("插入测试支付失败: %v", err)
	}
	redeemAt := time.Now()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin 失败: %v", err)
	}
	snap1, err := LoadCheckoutMemberSnapshot(ctx, tx, mID, 0, redeemAt, true)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("核销前读取快照失败: %v", err)
	}
	if err := ApplyCheckoutTx(ctx, tx, CheckoutApplyRequest{
		OrderID:   orderID,
		PaymentID: paymentID,
		SpotLabel: "吧台 2",
		Member:    snap1,
		Pricing: PricingResult{
			GrossCents:          3800,
			DiscountCents:       3800,
			PassDiscountCents:   3800,
			PassQuotaSavedCents: 3800,
			PassCupsUsed:        1,
			MemberPassID:        &p1.Pass.ID,
		},
		Now: redeemAt,
	}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("ApplyCheckoutTx 核销次卡失败: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 核销失败: %v", err)
	}

	// 耗尽后且尚未复购前，不应再把旧卡作为可用活跃卡返回
	snapExhausted, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, time.Now(), false)
	if err != nil {
		t.Fatalf("耗尽后读取快照失败: %v", err)
	}
	if snapExhausted.ActivePass != nil {
		t.Fatalf("总次数用尽的纯配额卡不应被选为活跃卡: got=%+v", snapExhausted.ActivePass)
	}

	// 复购同方案：必须立即生效（不顺延排队），且所有读取入口均选中新卡而非被已耗尽旧卡遮蔽
	p2, err := IssuePass(ctx, pool, mID, planID, "qr", "用完复购", "exhaust-2")
	if err != nil {
		t.Fatalf("耗尽后复购同方案失败: %v", err)
	}
	now := time.Now()
	if p2.Renewed || p2.Pass.StartsAt.After(now) || !p2.Pass.ExpiresAt.After(now) || p2.Pass.ID == p1.Pass.ID {
		t.Fatalf("耗尽后复购应立即生效而非顺延排队: p1=%d p2=%+v now=%v", p1.Pass.ID, p2, now)
	}

	snap2, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, now, false)
	if err != nil {
		t.Fatalf("复购后 LoadCheckoutMemberSnapshot 失败: %v", err)
	}
	if snap2.ActivePass == nil || snap2.ActivePass.ID != p2.Pass.ID || snap2.ActivePass.RemainingToday() != 1 {
		t.Fatalf("LoadCheckoutMemberSnapshot 应选中新卡(%d): got=%+v", p2.Pass.ID, snap2.ActivePass)
	}

	listed, err := ListMembers(ctx, pool, "13800138004", 0, "has_pass")
	if err != nil {
		t.Fatalf("ListMembers 失败: %v", err)
	}
	if len(listed) != 1 || listed[0].ActivePass == nil || listed[0].ActivePass.ID != p2.Pass.ID {
		t.Fatalf("ListMembers 应选中新卡(%d): got=%+v", p2.Pass.ID, listed)
	}

	searched, err := SearchMembers(ctx, pool, "13800138004", 10)
	if err != nil {
		t.Fatalf("SearchMembers 失败: %v", err)
	}
	if len(searched) != 1 || searched[0].ActivePass == nil || searched[0].ActivePass.ID != p2.Pass.ID {
		t.Fatalf("SearchMembers 应选中新卡(%d): got=%+v", p2.Pass.ID, searched)
	}
}

func TestAutoMemberNoCollisionAvoidsError(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	// 1 号会员手工占用 "M000002"
	m1ID, err := SaveMember(ctx, pool, Member{
		MemberNo: "M000002",
		Name:     "手工占位会员",
		Phone:    "13700137001",
		Active:   true,
	})
	if err != nil {
		t.Fatalf("创建 1 号占位会员失败: %v", err)
	}
	if m1ID != 1 {
		t.Fatalf("首个测试会员 ID = %d, 期望 1", m1ID)
	}

	// 2 号会员不填卡号，自动生成的 M000002 冲突后应自动避让并成功创建
	m2ID, err := SaveMember(ctx, pool, Member{
		Name:   "自动编号会员",
		Phone:  "13700137002",
		Active: true,
	})
	if err != nil {
		t.Fatalf("自动卡号冲突时建档应自动避让而非报错: %v", err)
	}
	detail, err := GetMemberDetail(ctx, pool, m2ID)
	if err != nil {
		t.Fatalf("GetMemberDetail(%d) 失败: %v", m2ID, err)
	}
	if detail.Member.MemberNo != "M000002-1" {
		t.Fatalf("避让后的自动卡号 = %q, 期望 %q", detail.Member.MemberNo, "M000002-1")
	}
}

func TestAdjustBalanceAndPointsIdemAndOverflow(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	mID, err := QuickCreateMember(ctx, pool, "调账幂等测试", "13500135001")
	if err != nil {
		t.Fatalf("QuickCreateMember 失败: %v", err)
	}

	// 1. 余额调账幂等重放不重复记账
	if err := AdjustMemberBalanceWithIdem(ctx, pool, mID, 5000, "活动补发余额", "bal-idem-1"); err != nil {
		t.Fatalf("首次余额调账失败: %v", err)
	}
	if err := AdjustMemberBalanceWithIdem(ctx, pool, mID, 5000, "活动补发余额", "bal-idem-1"); err != nil {
		t.Fatalf("重复幂等键余额调账应幂等返回 nil，实际 err=%v", err)
	}
	detail, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatalf("GetMemberDetail(余额幂等后) 失败: %v", err)
	}
	if detail.Member.BalanceCents != 5000 || len(detail.BalanceTxns) != 1 {
		t.Fatalf("余额幂等重放不应重复入账: balance=%d txns=%d", detail.Member.BalanceCents, len(detail.BalanceTxns))
	}

	// 2. 余额 int32 溢出必须返回 UserErr 且保持原余额不变
	nearMaxBal := math.MaxInt32 - 50
	if _, err := pool.Exec(ctx, `update members set balance_cents=$2 where id=$1`, mID, nearMaxBal); err != nil {
		t.Fatalf("预置临界余额失败: %v", err)
	}
	err = AdjustMemberBalanceWithIdem(ctx, pool, mID, 100, "余额溢出校验", "bal-overflow-1")
	if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("余额 int32 溢出应返回 UserErr，实际 err=%v", err)
	}
	detailAfterBal, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatalf("GetMemberDetail(余额溢出后) 失败: %v", err)
	}
	if detailAfterBal.Member.BalanceCents != nearMaxBal {
		t.Fatalf("余额溢出被拒绝后不应改动原值: got=%d, 期望 %d", detailAfterBal.Member.BalanceCents, nearMaxBal)
	}

	// 3. 积分调账幂等重放不重复记账
	if err := AdjustMemberPointsWithIdem(ctx, pool, mID, 300, "老客赠分", "pts-idem-1"); err != nil {
		t.Fatalf("首次积分调账失败: %v", err)
	}
	if err := AdjustMemberPointsWithIdem(ctx, pool, mID, 300, "老客赠分", "pts-idem-1"); err != nil {
		t.Fatalf("重复幂等键积分调账应幂等返回 nil，实际 err=%v", err)
	}
	detailPts, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatalf("GetMemberDetail(积分幂等后) 失败: %v", err)
	}
	if detailPts.Member.Points != 300 || len(detailPts.PointTxns) != 1 {
		t.Fatalf("积分幂等重放不应重复入账: points=%d txns=%d", detailPts.Member.Points, len(detailPts.PointTxns))
	}

	// 4. 积分 int32 溢出必须返回 UserErr 且保持原积分不变
	nearMaxPts := math.MaxInt32 - 50
	if _, err := pool.Exec(ctx, `update members set points=$2 where id=$1`, mID, nearMaxPts); err != nil {
		t.Fatalf("预置临界积分失败: %v", err)
	}
	err = AdjustMemberPointsWithIdem(ctx, pool, mID, 100, "积分溢出校验", "pts-overflow-1")
	if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("积分 int32 溢出应返回 UserErr，实际 err=%v", err)
	}
	detailAfterPts, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatalf("GetMemberDetail(积分溢出后) 失败: %v", err)
	}
	if detailAfterPts.Member.Points != nearMaxPts {
		t.Fatalf("积分溢出被拒绝后不应改动原值: got=%d, 期望 %d", detailAfterPts.Member.Points, nearMaxPts)
	}
}

func TestLoyaltyConfigSaveClearsPresetsAcrossRefresh(t *testing.T) {
	pool := platform.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	st := settings.NewSettingsStore(pool, "PourOps")
	if err := st.Refresh(ctx); err != nil {
		t.Fatalf("初始 SettingsStore.Refresh 失败: %v", err)
	}
	if len(st.Loyalty().RechargePresets) != 3 {
		t.Fatalf("默认初始化应有 3 个快捷充值档位，实际=%+v", st.Loyalty().RechargePresets)
	}

	svc := NewService(pool, nil, st, nil)
	form := url.Values{
		"points_per_yuan":    {"2"},
		"points_redeem_rate": {"50"},
		"points_max_pct":     {"40"},
		"presets_present":    {"1"},
		"preset_pay":         {"", "", ""},
		"preset_bonus":       {"", "", ""},
	}
	rec := postForm(svc.LoyaltyConfigSave, ctx, "/admin/discounts/config", form)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/discounts" {
		t.Fatalf("LoyaltyConfigSave 响应异常: code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	msg, errMsg := platform.ReadFlashCookies(rec.Result().Cookies())
	if errMsg != "" || msg == "" {
		t.Fatalf("清空快捷充值档位保存失败: msg=%q err=%q", msg, errMsg)
	}

	cur := st.Loyalty()
	if cur.RechargePresets == nil || len(cur.RechargePresets) != 0 {
		t.Fatalf("保存后内存中快捷充值档位应为空切片 []，实际=%#v", cur.RechargePresets)
	}
	if cur.PointsPerYuan != 2 || cur.PointsRedeemRate != 50 || cur.PointsMaxPct != 40 {
		t.Fatalf("积分配置未同步更新: %+v", cur)
	}

	// 同实例 Refresh 及新实例 Refresh 均不得把空档位复活成默认 3 档
	if err := st.Refresh(ctx); err != nil {
		t.Fatalf("st.Refresh 失败: %v", err)
	}
	if len(st.Loyalty().RechargePresets) != 0 {
		t.Fatalf("同实例 Refresh 后空档位被误复活: %+v", st.Loyalty().RechargePresets)
	}

	fresh := settings.NewSettingsStore(pool, "PourOps")
	if err := fresh.Refresh(ctx); err != nil {
		t.Fatalf("fresh.Refresh 失败: %v", err)
	}
	freshCfg := fresh.Loyalty()
	if freshCfg.RechargePresets == nil || len(freshCfg.RechargePresets) != 0 {
		t.Fatalf("新实例 Refresh 后空档位被误复活: %#v", freshCfg.RechargePresets)
	}
	if freshCfg.PointsPerYuan != 2 || freshCfg.PointsRedeemRate != 50 || freshCfg.PointsMaxPct != 40 {
		t.Fatalf("新实例 Refresh 后积分参数不一致: %+v", freshCfg)
	}

	// 直接通过 SaveLoyalty 显式写入空切片 [] 也应跨 Refresh 持久化为空
	saved, err := fresh.SaveLoyalty(ctx, settings.LoyaltyConfig{
		PointsPerYuan:    1,
		PointsRedeemRate: 100,
		PointsMaxPct:     50,
		RechargePresets:  []settings.RechargePreset{},
	})
	if err != nil {
		t.Fatalf("SaveLoyalty 空切片失败: %v", err)
	}
	if saved.RechargePresets == nil || len(saved.RechargePresets) != 0 {
		t.Fatalf("SaveLoyalty 返回应保留空切片: %#v", saved.RechargePresets)
	}
	if err := st.Refresh(ctx); err != nil {
		t.Fatalf("二次 st.Refresh 失败: %v", err)
	}
	if len(st.Loyalty().RechargePresets) != 0 {
		t.Fatalf("SaveLoyalty 后 Refresh 空档位被误复活: %+v", st.Loyalty().RechargePresets)
	}
}
