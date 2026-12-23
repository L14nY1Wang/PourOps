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
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/testutil"
	"pourops/migrations"
)

func TestMemberLifecycleRechargePassAndRenewal(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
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
	pool := testutil.NewTestPool(t, migrations.FS)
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
	pool := testutil.NewTestPool(t, migrations.FS)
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
	pool := testutil.NewTestPool(t, migrations.FS)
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
	pool := testutil.NewTestPool(t, migrations.FS)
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
	pool := testutil.NewTestPool(t, migrations.FS)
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
	pool := testutil.NewTestPool(t, migrations.FS)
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
	pool := testutil.NewTestPool(t, migrations.FS)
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

func TestPassRecognitionRefundBalanceAndQueueShift(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	mID, err := QuickCreateMember(ctx, pool, "退卡排队测试", "13800138111")
	if err != nil {
		t.Fatal(err)
	}
	// 实充 ¥500 + 赠金 ¥500（本金占比恰好 50%）
	if _, err := RechargeMember(ctx, pool, mID, 50000, 50000, "qr", "活动充值", "rc-ref-1"); err != nil {
		t.Fatal(err)
	}

	plans, err := ListPassPlans(ctx, pool, true)
	if err != nil || len(plans) == 0 {
		t.Fatal("缺少默认月卡方案")
	}
	plan := plans[0] // 29900 分，31 天每日 1 杯

	// 连续开 3 张同方案卡（第 1 张余额购，第 2、3 张续费排队）
	p1, err := IssuePass(ctx, pool, mID, plan.ID, "balance", "首卡余额", "ps-ref-1")
	if err != nil {
		t.Fatalf("开首卡失败: %v", err)
	}
	if p1.Pass.DurationDays != plan.DurationDays {
		t.Fatalf("member_passes.duration_days = %d, 期望 %d", p1.Pass.DurationDays, plan.DurationDays)
	}
	// 29900 * 50% = 14950 本金扣减 -> 余额 70100, 本金 35050
	dAfterBuy, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatal(err)
	}
	if dAfterBuy.Member.BalanceCents != 100000-29900 || dAfterBuy.Member.PrincipalBalanceCents != 50000-14950 {
		t.Fatalf("余额购卡本金占比扣减不符: bal=%d prin=%d", dAfterBuy.Member.BalanceCents, dAfterBuy.Member.PrincipalBalanceCents)
	}

	p2, err := IssuePass(ctx, pool, mID, plan.ID, "cash", "续卡1", "ps-ref-2")
	if err != nil {
		t.Fatal(err)
	}
	p3, err := IssuePass(ctx, pool, mID, plan.ID, "cash", "续卡2", "ps-ref-3")
	if err != nil {
		t.Fatal(err)
	}
	if !p2.Renewed || !p3.Renewed || !p3.Pass.StartsAt.Equal(p2.Pass.ExpiresAt) {
		t.Fatalf("排队续费卡时间链异常: p1=%+v p2=%+v p3=%+v", p1.Pass, p2.Pass, p3.Pass)
	}

	// 核销首卡 1 杯，验证按杯权责折算落库与 CheckoutApplyResult 返回
	var orderID, payID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot, member_id) values ('bar-1', $1) returning id`, mID).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id, member_pass_id)
		values ($1, 0, 1, 'pass', $2, $3) returning id`, orderID, mID, p1.Pass.ID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	snap, err := LoadCheckoutMemberSnapshot(ctx, tx, mID, 0, now, true)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	applyRes, err := ApplyCheckoutWithResultTx(ctx, tx, CheckoutApplyRequest{
		OrderID:   orderID,
		PaymentID: payID,
		SpotLabel: "吧台 1",
		Member:    snap,
		Pricing: PricingResult{
			GrossCents:          4500,
			DiscountCents:       4500,
			PassDiscountCents:   4500,
			PassQuotaSavedCents: 4500,
			PassCupsUsed:        1,
			MemberPassID:        &p1.Pass.ID,
		},
		Now: now,
	})
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("ApplyCheckoutWithResultTx 失败: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wantRec := CalcPassRecognizedCents(29900, 0, 1, 31, 0, 1, 0) // 964
	if applyRes.PassRecognizedCents != wantRec {
		t.Fatalf("PassRecognizedCents = %d, want %d", applyRes.PassRecognizedCents, wantRec)
	}

	// 超额自定义退款必须拒绝
	if _, err := RefundPass(ctx, pool, p1.Pass.ID, 30000, "超额测试"); err == nil {
		t.Fatal("超过卡价上限的退款必须被拒绝")
	}

	// 自动按未核销余值退款：退 29900 - 964 = 28936 至储值余额，按 50% 本金占比还原 14468，且 p2/p3 连续前移
	refunded, err := RefundPass(ctx, pool, p1.Pass.ID, -1, "搬家退卡")
	if err != nil {
		t.Fatalf("RefundPass(auto) 失败: %v", err)
	}
	wantRefund := 29900 - wantRec
	if refunded != wantRefund {
		t.Fatalf("refunded = %d, want %d", refunded, wantRefund)
	}

	detail, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatal(err)
	}
	wantBal := (100000 - 29900) + wantRefund
	wantPrin := (50000 - 14950) + (wantRefund+1)/2 // 50% 占比四舍五入 = 14468
	if detail.Member.BalanceCents != wantBal || detail.Member.PrincipalBalanceCents != wantPrin {
		t.Fatalf("退卡返还储值与本金不对: bal=%d(want %d) prin=%d(want %d)",
			detail.Member.BalanceCents, wantBal, detail.Member.PrincipalBalanceCents, wantPrin)
	}
	if len(detail.BalanceTxns) == 0 || detail.BalanceTxns[0].Kind != "refund" || detail.BalanceTxns[0].DeltaCents != wantRefund {
		t.Fatalf("退卡应写入 kind='refund' 流水: %+v", detail.BalanceTxns)
	}

	// 检查 p1 已作废记退款，p2 已立即前移生效，p3 紧跟 p2
	byID := make(map[int64]PassInfo, len(detail.Passes))
	for _, p := range detail.Passes {
		byID[p.ID] = p
	}
	gp1, gp2, gp3 := byID[p1.Pass.ID], byID[p2.Pass.ID], byID[p3.Pass.ID]
	if gp1.Status != "revoked" || gp1.RefundCents != wantRefund || gp1.RefundedAt == nil || gp1.RefundNote != "搬家退卡" {
		t.Fatalf("被退卡状态不对: %+v", gp1)
	}
	if !gp2.IsActiveAt(time.Now()) {
		t.Fatalf("首张排队续期卡 p2 应前移至当前立即生效: p2=%+v", gp2)
	}
	if !gp3.StartsAt.Equal(gp2.ExpiresAt) {
		t.Fatalf("次张排队续期卡 p3 应紧跟前移后的 p2 到期时间: p2.Exp=%v p3.Start=%v", gp2.ExpiresAt, gp3.StartsAt)
	}

	// 测试 HTTP 处理器 refund_mode=none 与 custom
	svc := NewService(pool, nil, nil, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/members/{id}/passes/{passID}/revoke", svc.MemberRevokePass)
	reqNone := httptest.NewRequest(http.MethodPost,
		"/admin/members/"+strconv.FormatInt(mID, 10)+"/passes/"+strconv.FormatInt(p3.Pass.ID, 10)+"/revoke",
		strings.NewReader(url.Values{"refund_mode": {"none"}, "note": {"仅作废不退"}}.Encode())).WithContext(ctx)
	reqNone.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recNone := httptest.NewRecorder()
	mux.ServeHTTP(recNone, reqNone)
	if recNone.Code != http.StatusSeeOther {
		t.Fatalf("refund_mode=none 状态码 = %d", recNone.Code)
	}
	var p3Refund int
	if err := pool.QueryRow(ctx, `select refund_cents from member_passes where id=$1`, p3.Pass.ID).Scan(&p3Refund); err != nil {
		t.Fatal(err)
	}
	if p3Refund != 0 {
		t.Fatalf("refund_mode=none 应记录 refund_cents=0, got=%d", p3Refund)
	}

	reqCustom := httptest.NewRequest(http.MethodPost,
		"/admin/members/"+strconv.FormatInt(mID, 10)+"/passes/"+strconv.FormatInt(p2.Pass.ID, 10)+"/revoke",
		strings.NewReader(url.Values{"refund_mode": {"custom"}, "refund_yuan": {"100"}, "note": {"协商退100"}}.Encode())).WithContext(ctx)
	reqCustom.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recCustom := httptest.NewRecorder()
	mux.ServeHTTP(recCustom, reqCustom)
	if recCustom.Code != http.StatusSeeOther {
		t.Fatalf("refund_mode=custom 状态码 = %d", recCustom.Code)
	}
	var p2Refund int
	if err := pool.QueryRow(ctx, `select refund_cents from member_passes where id=$1`, p2.Pass.ID).Scan(&p2Refund); err != nil {
		t.Fatal(err)
	}
	if p2Refund != 10000 {
		t.Fatalf("refund_mode=custom 应记录 refund_cents=10000, got=%d", p2Refund)
	}
}

func TestReverseCheckoutLoyaltyTxFullReversalAndVIPProtection(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	// 1. 普通会员储值 + 积分 + 月卡 + 消费达标升档常客，随后整笔退单完整冲正并降回普通等级
	mID, err := QuickCreateMember(ctx, pool, "冲正全链路测试", "13800138222")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RechargeMember(ctx, pool, mID, 100000, 100000, "qr", "50%本金充值", "rc-rev-1"); err != nil {
		t.Fatal(err)
	}
	if err := AdjustMemberPoints(ctx, pool, mID, 500, "初始积分"); err != nil {
		t.Fatal(err)
	}
	plans, _ := ListPassPlans(ctx, pool, true)
	pRes, err := IssuePass(ctx, pool, mID, plans[0].ID, "cash", "办卡", "ps-rev-1")
	if err != nil {
		t.Fatal(err)
	}

	var orderID, payID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot, member_id) values ('bar-3', $1) returning id`, mID).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id, member_pass_id, balance_paid_cents, points_spent, points_earned)
		values ($1, 120000, 2, 'balance', $2, $3, 120000, 500, 1200) returning id`, orderID, mID, pRes.Pass.ID).Scan(&payID); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	tx1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap1, err := LoadCheckoutMemberSnapshot(ctx, tx1, mID, 0, now, true)
	if err != nil {
		_ = tx1.Rollback(ctx)
		t.Fatal(err)
	}
	applyRes, err := ApplyCheckoutWithResultTx(ctx, tx1, CheckoutApplyRequest{
		OrderID:   orderID,
		PaymentID: payID,
		SpotLabel: "吧台 3",
		Member:    snap1,
		Pricing: PricingResult{
			GrossCents:          125000,
			AmountCents:         120000,
			DiscountCents:       5000,
			PassDiscountCents:   4500,
			PassQuotaSavedCents: 4500,
			PassCupsUsed:        1,
			MemberPassID:        &pRes.Pass.ID,
			BalancePaidCents:    120000,
			PointsSpent:         500,
			PointsEarned:        1200,
			LifetimeSpentDelta:  120000,
		},
		Now: now,
	})
	if err != nil {
		_ = tx1.Rollback(ctx)
		t.Fatalf("ApplyCheckoutWithResultTx 失败: %v", err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	midDetail, _ := GetMemberDetail(ctx, pool, mID)
	if midDetail.Member.TierName != "常客会员" || midDetail.Member.LifetimeOrders != 1 || midDetail.Member.Points != 1200 {
		t.Fatalf("结账后应自动升档常客且积分 1200: %+v", midDetail.Member)
	}

	// 执行整单冲正
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	revRes, err := ReverseCheckoutLoyaltyTx(ctx, tx2, CheckoutReverseParams{
		PaymentID:                     payID,
		OrderID:                       orderID,
		MemberID:                      mID,
		OrderHasOtherPositivePayments: false,
		AmountCents:                   120000,
		BalancePaidCents:              120000,
		PointsEarned:                  1200,
		PointsSpent:                   500,
		Note:                          "整单退款测试",
	})
	if err != nil {
		_ = tx2.Rollback(ctx)
		t.Fatalf("ReverseCheckoutLoyaltyTx 失败: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if revRes.PrincipalRefundCents != 60000 || revRes.PassCupsRestored != 1 ||
		revRes.PassRecognizedReversed != applyRes.PassRecognizedCents || revRes.PointsDelta != -700 {
		t.Fatalf("冲正结果不符: %+v (applyRes=%+v)", revRes, applyRes)
	}

	afterDetail, err := GetMemberDetail(ctx, pool, mID)
	if err != nil {
		t.Fatal(err)
	}
	if afterDetail.Member.BalanceCents != 200000 || afterDetail.Member.PrincipalBalanceCents != 100000 ||
		afterDetail.Member.Points != 500 || afterDetail.Member.LifetimeSpentCents != 0 ||
		afterDetail.Member.LifetimeOrders != 0 || afterDetail.Member.TierName != "普通会员" {
		t.Fatalf("冲正后会员状态应完全还原: %+v", afterDetail.Member)
	}
	// 月卡核销次数与当日可用额应完全恢复
	snapAfter, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if snapAfter.ActivePass == nil || snapAfter.ActivePass.UsedTotal != 0 || snapAfter.ActivePass.UsedToday != 0 || snapAfter.ActivePass.RecognizedCents != 0 {
		t.Fatalf("冲正后月卡应完全恢复可用: %+v", snapAfter.ActivePass)
	}

	// 2. 手工指定高折 VIP（min_spent=0, 8折）退单冲正绝不被降级，且拆分单存在其他正付款时不扣减 lifetime_orders
	vipTierID, err := SaveTier(ctx, pool, Tier{
		Name: "退单保护VIP", SortOrder: 1, MinSpentCents: 0, DiscountBPS: 8000, ApplyScope: "all", PointsRateBPS: 15000, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	vipID, err := SaveMember(ctx, pool, Member{Name: "手工VIP", Phone: "13800138223", TierID: &vipTierID, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `update members set lifetime_spent_cents=50000, lifetime_orders=2 where id=$1`, vipID); err != nil {
		t.Fatal(err)
	}
	tx3, _ := pool.Begin(ctx)
	if _, err := ReverseCheckoutLoyaltyTx(ctx, tx3, CheckoutReverseParams{
		MemberID:                      vipID,
		OrderHasOtherPositivePayments: true,
		AmountCents:                   50000,
		Note:                          "拆分单部分退单",
	}); err != nil {
		_ = tx3.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx3.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	vipAfter, _ := GetMemberDetail(ctx, pool, vipID)
	if vipAfter.Member.TierIDVal() != vipTierID || vipAfter.Member.LifetimeOrders != 2 || vipAfter.Member.LifetimeSpentCents != 0 {
		t.Fatalf("手工 VIP 应保持原等级且同单尚有其他正付款时不减订单数: %+v", vipAfter.Member)
	}
}

func TestSearchMembersForStaffBlocksOracleAndEnumeration(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	m1, err := QuickCreateMember(ctx, pool, "张三丰", "13812348000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := QuickCreateMember(ctx, pool, "李四光", "13899997777"); err != nil {
		t.Fatal(err)
	}
	d1, err := GetMemberDetail(ctx, pool, m1)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 禁止 M000 前缀遍历与前中段子串逐位探测 Oracle
	for _, probe := range []string{"", "M000", "M0000", "1381", "13812", "138123", "1381234", "张三", "1234", strings.Repeat("1", 41)} {
		got, err := SearchMembersForStaff(ctx, pool, probe, 12)
		if err != nil || len(got) != 0 {
			t.Fatalf("SearchMembersForStaff(%q) 不应泄露记录: len=%d err=%v", probe, len(got), err)
		}
	}

	// 2. 4 位手机尾号精确命中
	byTail, err := SearchMembersForStaff(ctx, pool, "8000", 12)
	if err != nil || len(byTail) != 1 || byTail[0].ID != m1 {
		t.Fatalf("尾号 8000 应命中 m1(%d): got=%+v err=%v", m1, byTail, err)
	}

	// 3. 完整手机号精确命中
	byPhone, err := SearchMembersForStaff(ctx, pool, "13812348000", 12)
	if err != nil || len(byPhone) != 1 || byPhone[0].ID != m1 {
		t.Fatalf("完整手机号应精确命中 m1(%d): got=%+v err=%v", m1, byPhone, err)
	}

	// 4. 完整会员卡号大小写不敏感精确命中
	byNo, err := SearchMembersForStaff(ctx, pool, strings.ToLower(d1.Member.MemberNo), 12)
	if err != nil || len(byNo) != 1 || byNo[0].ID != m1 {
		t.Fatalf("完整卡号(%s)应精确命中 m1(%d): got=%+v err=%v", d1.Member.MemberNo, m1, byNo, err)
	}

	// 5. 管理端 SearchMembers 超 64 字符拦截
	overLen, err := SearchMembers(ctx, pool, strings.Repeat("a", 65), 12)
	if err != nil || len(overLen) != 0 {
		t.Fatalf("SearchMembers 超 64 字符应返回空: len=%d err=%v", len(overLen), err)
	}
}

func TestMultiPassSmartSelectionAndOverviewFilter(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	mID, err := QuickCreateMember(ctx, pool, "多卡会员", "13800138333")
	if err != nil {
		t.Fatal(err)
	}
	planQuota1, err := SavePassPlan(ctx, pool, PassPlan{
		Name: "10天每日1杯A", PriceCents: 10000, DurationDays: 10, Scope: "beer", BenefitType: "free_quota", DailyLimit: 1, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	planQuota2, err := SavePassPlan(ctx, pool, PassPlan{
		Name: "20天每日1杯B", PriceCents: 20000, DurationDays: 20, Scope: "beer", BenefitType: "free_quota", DailyLimit: 1, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	planDisc, err := SavePassPlan(ctx, pool, PassPlan{
		Name: "31天全场85折", PriceCents: 9900, DurationDays: 31, Scope: "all", BenefitType: "discount", DiscountBPS: 8500, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	pA, err := IssuePass(ctx, pool, mID, planQuota1, "cash", "", "mp-a")
	if err != nil {
		t.Fatal(err)
	}
	pB, err := IssuePass(ctx, pool, mID, planQuota2, "cash", "", "mp-b")
	if err != nil {
		t.Fatal(err)
	}
	pDisc, err := IssuePass(ctx, pool, mID, planDisc, "cash", "", "mp-d")
	if err != nil {
		t.Fatal(err)
	}
	// 再续费一张排队卡（未生效）
	pQueued, err := IssuePass(ctx, pool, mID, planQuota1, "cash", "", "mp-q")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	// 1. 初始优先选中到期最早且有当日配额的 pA，且 ActivePasses 包含全部 3 张当前有效卡
	snap0, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, now, false)
	if err != nil || snap0.ActivePass == nil || snap0.ActivePass.ID != pA.Pass.ID || len(snap0.ActivePasses) != 3 {
		t.Fatalf("初始应选中 pA(%d) 且 ActivePasses=3: got=%+v", pA.Pass.ID, snap0)
	}

	// SkipPass=true 时不读取月卡
	snapSkip, err := LoadCheckoutMemberSnapshotOpts(ctx, pool, mID, now, MemberSnapshotOptions{SkipPass: true})
	if err != nil || snapSkip.ActivePass != nil || len(snapSkip.ActivePasses) != 0 {
		t.Fatalf("SkipPass=true 不应加载月卡: %+v", snapSkip)
	}

	// 核销 pA 今日配额 -> 下一次自动切换为尚有配额的 pB（不再被先到期的 pA 遮蔽！）
	var ord1, pay1, pay2 int64
	_ = pool.QueryRow(ctx, `insert into orders (spot, member_id) values ('bar-4', $1) returning id`, mID).Scan(&ord1)
	_ = pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id, member_pass_id) values ($1, 0, 1, 'pass', $2, $3) returning id`, ord1, mID, pA.Pass.ID).Scan(&pay1)
	txA, _ := pool.Begin(ctx)
	sA, _ := LoadCheckoutMemberSnapshot(ctx, txA, mID, 0, now, true)
	if err := ApplyCheckoutTx(ctx, txA, CheckoutApplyRequest{
		OrderID: ord1, PaymentID: pay1, SpotLabel: "吧台 4", Member: sA,
		Pricing: PricingResult{PassCupsUsed: 1, PassDiscountCents: 4000, PassQuotaSavedCents: 4000, MemberPassID: &pA.Pass.ID},
		Now:     now,
	}); err != nil {
		_ = txA.Rollback(ctx)
		t.Fatal(err)
	}
	_ = txA.Commit(ctx)

	snap1, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, now, false)
	if err != nil || snap1.ActivePass == nil || snap1.ActivePass.ID != pB.Pass.ID {
		t.Fatalf("pA 今日配额用尽后应自动选中 pB(%d): got=%+v", pB.Pass.ID, snap1.ActivePass)
	}
	// ListMembers / SearchMembers / SearchMembersForStaff / GetMemberDetail 均保持一致选中 pB
	if ms, _ := ListMembers(ctx, pool, "13800138333", 0, "has_pass"); len(ms) != 1 || ms[0].ActivePass == nil || ms[0].ActivePass.ID != pB.Pass.ID {
		t.Fatalf("ListMembers 应选中 pB: %+v", ms)
	}
	if sm, _ := SearchMembersForStaff(ctx, pool, "8333", 12); len(sm) != 1 || sm[0].ActivePass == nil || sm[0].ActivePass.ID != pB.Pass.ID {
		t.Fatalf("SearchMembersForStaff 应选中 pB: %+v", sm)
	}

	// 再核销 pB 今日配额 -> 两张免杯卡今日均已用尽，自动回落选中 85 折包月卡 pDisc
	_ = pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id, member_pass_id) values ($1, 0, 1, 'pass', $2, $3) returning id`, ord1, mID, pB.Pass.ID).Scan(&pay2)
	txB, _ := pool.Begin(ctx)
	sB, _ := LoadCheckoutMemberSnapshot(ctx, txB, mID, 0, now, true)
	if err := ApplyCheckoutTx(ctx, txB, CheckoutApplyRequest{
		OrderID: ord1, PaymentID: pay2, SpotLabel: "吧台 4", Member: sB,
		Pricing: PricingResult{PassCupsUsed: 1, PassDiscountCents: 4000, PassQuotaSavedCents: 4000, MemberPassID: &pB.Pass.ID},
		Now:     now,
	}); err != nil {
		_ = txB.Rollback(ctx)
		t.Fatal(err)
	}
	_ = txB.Commit(ctx)

	snap2, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, now, false)
	if err != nil || snap2.ActivePass == nil || snap2.ActivePass.ID != pDisc.Pass.ID {
		t.Fatalf("两张免杯卡今日用尽后应自动切换至折扣卡 pDisc(%d): got=%+v", pDisc.Pass.ID, snap2.ActivePass)
	}

	// ListPassesOverview("active") 不应包含待生效排队卡 pQueued
	activeOverview, err := ListPassesOverview(ctx, pool, "active")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range activeOverview {
		if row.Pass.ID == pQueued.Pass.ID {
			t.Fatalf("ListPassesOverview(active) 不应包含待生效排队卡 #%d", pQueued.Pass.ID)
		}
	}
}

func TestConcurrentApplyCheckoutGuardAndIdemKindIsolation(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	mID, err := QuickCreateMember(ctx, pool, "并发与幂等隔离", "13800138444")
	if err != nil {
		t.Fatal(err)
	}
	// 1. 充值（含赠金）-> 消费 -> 同 key 重放验证精确回查原赠金与原余额 -> 同 key 调账验证 kind 隔离
	rec1, err := RechargeMember(ctx, pool, mID, 50000, 5000, "qr", "首充", "shared-idem-1")
	if err != nil || rec1.BalanceAfterCents != 55000 || rec1.BonusCents != 5000 {
		t.Fatalf("首充失败: %+v err=%v", rec1, err)
	}
	if err := AdjustMemberBalance(ctx, pool, mID, -50000, "先花掉部分"); err != nil {
		t.Fatal(err)
	}
	recReplay, err := RechargeMember(ctx, pool, mID, 50000, 5000, "qr", "重放", "shared-idem-1")
	if err != nil || !recReplay.Replayed || recReplay.BonusCents != 5000 || recReplay.BalanceAfterCents != 55000 {
		t.Fatalf("充值重放应精确回查原赠金 5000 与充后余额 55000: got=%+v err=%v", recReplay, err)
	}
	// 相同 idem key 用于 kind='adjust' 不得被 recharge key 误吞
	if err := AdjustMemberBalanceWithIdem(ctx, pool, mID, -1000, "同key调账隔离测试", "shared-idem-1"); err != nil {
		t.Fatalf("同 key 不同 kind 的调账应成功: %v", err)
	}
	dAfterIso, _ := GetMemberDetail(ctx, pool, mID)
	if dAfterIso.Member.BalanceCents != 4000 {
		t.Fatalf("调账隔离后余额应为 4000, got=%d", dAfterIso.Member.BalanceCents)
	}

	// 2. 并发扣款与月卡核销：即使调用方未传 lockForUpdate=true 读取快照，ApplyCheckoutWithResultTx 内部相对增量+锁守卫仍保证仅 1 笔成功不扣穿
	plans, _ := ListPassPlans(ctx, pool, true)
	pRes, err := IssuePass(ctx, pool, mID, plans[0].ID, "cash", "", "conc-pass")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// 故意不加锁预读同一份快照（余额 4000、月卡今剩 1 杯）
	staleSnap, err := LoadCheckoutMemberSnapshot(ctx, pool, mID, 0, now, false)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 6
	orderIDs := make([]int64, workers)
	payIDs := make([]int64, workers)
	for i := 0; i < workers; i++ {
		if err := pool.QueryRow(ctx, `insert into orders (spot, member_id) values ($1, $2) returning id`,
			"temp-"+strconv.Itoa(i+1), mID).Scan(&orderIDs[i]); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id, member_pass_id, balance_paid_cents)
			values ($1, 3000, 1, 'balance', $2, $3, 3000) returning id`, orderIDs[i], mID, pRes.Pass.ID).Scan(&payIDs[i]); err != nil {
			t.Fatal(err)
		}
	}

	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tx, berr := pool.Begin(ctx)
			if berr != nil {
				errCh <- berr
				return
			}
			defer tx.Rollback(ctx)
			_, aerr := ApplyCheckoutWithResultTx(ctx, tx, CheckoutApplyRequest{
				OrderID:   orderIDs[idx],
				PaymentID: payIDs[idx],
				SpotLabel: "并发台",
				Member:    staleSnap,
				Pricing: PricingResult{
					GrossCents:          7500,
					AmountCents:         3000,
					DiscountCents:       4500,
					PassDiscountCents:   4500,
					PassQuotaSavedCents: 4500,
					PassCupsUsed:        1,
					MemberPassID:        &pRes.Pass.ID,
					BalancePaidCents:    3000,
					LifetimeSpentDelta:  3000,
				},
				Now: now,
			})
			if aerr != nil {
				errCh <- aerr
				return
			}
			errCh <- tx.Commit(ctx)
		}(i)
	}
	wg.Wait()
	close(errCh)

	okCount := 0
	for e := range errCh {
		if e == nil {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("6 并发抢扣余额 4000（每笔 3000）+ 月卡日限 1 杯应仅 1 笔成功, 实际 okCount=%d", okCount)
	}
	finalDetail, _ := GetMemberDetail(ctx, pool, mID)
	if finalDetail.Member.BalanceCents != 1000 {
		t.Fatalf("并发后最终余额应为 1000, got=%d", finalDetail.Member.BalanceCents)
	}
	var passUsed int
	_ = pool.QueryRow(ctx, `select used_total from member_passes where id=$1`, pRes.Pass.ID).Scan(&passUsed)
	if passUsed != 1 {
		t.Fatalf("并发后月卡核销总次应为 1, got=%d", passUsed)
	}

	// 3. 同一 order_id 多次正金额拆单支付，lifetime_orders 仅计 1 次
	var splitOrder, splitPay1, splitPay2 int64
	_ = pool.QueryRow(ctx, `insert into orders (spot, member_id) values ('bar-9', $1) returning id`, mID).Scan(&splitOrder)
	_ = pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id) values ($1, 1000, 1, 'qr', $2) returning id`, splitOrder, mID).Scan(&splitPay1)
	txS1, _ := pool.Begin(ctx)
	sS1, _ := LoadCheckoutMemberSnapshot(ctx, txS1, mID, 0, now, true)
	if err := ApplyCheckoutTx(ctx, txS1, CheckoutApplyRequest{
		OrderID: splitOrder, PaymentID: splitPay1, SpotLabel: "吧台 9", Member: sS1,
		Pricing: PricingResult{AmountCents: 1000, LifetimeSpentDelta: 1000}, Now: now,
	}); err != nil {
		_ = txS1.Rollback(ctx)
		t.Fatal(err)
	}
	_ = txS1.Commit(ctx)

	_ = pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, method, member_id) values ($1, 2000, 1, 'qr', $2) returning id`, splitOrder, mID).Scan(&splitPay2)
	txS2, _ := pool.Begin(ctx)
	sS2, _ := LoadCheckoutMemberSnapshot(ctx, txS2, mID, 0, now, true)
	if err := ApplyCheckoutTx(ctx, txS2, CheckoutApplyRequest{
		OrderID: splitOrder, PaymentID: splitPay2, SpotLabel: "吧台 9", Member: sS2,
		Pricing: PricingResult{AmountCents: 2000, LifetimeSpentDelta: 2000}, Now: now,
	}); err != nil {
		_ = txS2.Rollback(ctx)
		t.Fatal(err)
	}
	_ = txS2.Commit(ctx)

	afterSplit, _ := GetMemberDetail(ctx, pool, mID)
	// 前面并发成功 1 单 + 本拆单计 1 单 = 2 单（非 3 单）
	if afterSplit.Member.LifetimeOrders != 2 {
		t.Fatalf("同订单拆单支付 2 次应仅计 1 单（总计 2 单）, got=%d", afterSplit.Member.LifetimeOrders)
	}
}

func TestAuditLogsStrictPayMethodAndPassPlanNormalization(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActorRole(platform.WithActor(context.Background(), "boss"), "boss")

	// 1. 非法非空收款方式必须报错，空串仍默认 qr
	mID, err := QuickCreateMember(ctx, pool, "校验测试", "13800138555")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RechargeMember(ctx, pool, mID, 1000, 0, "bitcoin", "", "bad-m-1"); err == nil {
		t.Fatal("非法收款方式应返回 UserErr")
	}
	if res, err := RechargeMember(ctx, pool, mID, 1000, 0, "", "", "def-m-1"); err != nil || res.PayMethod != "qr" {
		t.Fatalf("空收款方式应默认 qr: res=%+v err=%v", res, err)
	}
	plans, _ := ListPassPlans(ctx, pool, true)
	if _, err := IssuePass(ctx, pool, mID, plans[0].ID, "crypto", "", "bad-p-1"); err == nil {
		t.Fatal("办卡非法收款方式应返回 UserErr")
	}

	// 2. 纯折扣月卡方案自动清零配额字段，并拦截 10 折
	if _, err := SavePassPlan(ctx, pool, PassPlan{
		Name: "无效10折卡", PriceCents: 1000, DurationDays: 31, Scope: "all", BenefitType: "discount", DiscountBPS: 10000, Active: true,
	}); err == nil {
		t.Fatal("包月折扣卡 10 折应被拦截")
	}
	discPlanID, err := SavePassPlan(ctx, pool, PassPlan{
		Name: "纯折扣9折卡", PriceCents: 9900, DurationDays: 31, Scope: "all", BenefitType: "discount",
		DailyLimit: 5, TotalLimit: 30, MaxML: 500, MaxUnitCents: 4000, DiscountBPS: 9000, Active: true,
	})
	if err != nil {
		t.Fatalf("SavePassPlan(discount) 失败: %v", err)
	}
	gotPlan, err := GetPassPlan(ctx, pool, discPlanID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPlan.DailyLimit != 0 || gotPlan.TotalLimit != 0 || gotPlan.MaxML != 0 || gotPlan.MaxUnitCents != 0 {
		t.Fatalf("纯折扣月卡应清零配额无关字段: %+v", gotPlan)
	}
	if err := TogglePassPlan(ctx, pool, discPlanID); err != nil {
		t.Fatal(err)
	}

	// 3. 会员编辑/停启用、等级、折扣规则（含 OncePerOrder）均写入对应营运审计流水
	if _, err := SaveMember(ctx, pool, Member{ID: mID, Name: "校验测试改名", Phone: "13800138555", Active: true}); err != nil {
		t.Fatal(err)
	}
	if err := ToggleMember(ctx, pool, mID); err != nil {
		t.Fatal(err)
	}
	tierID, err := SaveTier(ctx, pool, Tier{Name: "审计等级", MinSpentCents: 50000, DiscountBPS: 9200, ApplyScope: "all", PointsRateBPS: 11000, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := ToggleTier(ctx, pool, tierID); err != nil {
		t.Fatal(err)
	}
	ruleID, err := SaveDiscountRule(ctx, pool, DiscountRule{
		Name: "每单一次立减", Kind: "fixed", FixedCents: 500, Scope: "all", OncePerOrder: true, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	gotRule, err := GetDiscountRule(ctx, pool, ruleID)
	if err != nil || !gotRule.OncePerOrder {
		t.Fatalf("OncePerOrder 未正确持久化: rule=%+v err=%v", gotRule, err)
	}
	if err := ToggleDiscountRule(ctx, pool, ruleID); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDiscountRule(ctx, pool, ruleID); err != nil {
		t.Fatal(err)
	}

	for _, opKind := range []string{
		platform.OpTierUpdate,
		platform.OpDiscountRule,
		platform.OpPassPlan,
		platform.OpMemberUpdate,
	} {
		var cnt int
		if err := pool.QueryRow(ctx, `select count(*)::int from operation_events where kind=$1`, opKind).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt < 2 {
			t.Fatalf("营运审计流水 %q 期望 >= 2 条, 实际 %d", opKind, cnt)
		}
	}
}
