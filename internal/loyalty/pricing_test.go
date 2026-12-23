package loyalty

import (
	"testing"
	"time"

	"pourops/internal/settings"
	"pourops/internal/ui"
)

func TestCalculateCheckoutRoleGuards(t *testing.T) {
	lines := []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "IPA", UnitCents: 5000, Qty: 1, ML: 330}}
	restrictedRule := &DiscountRule{ID: 3, Name: "85折", Kind: "percent", DiscountBPS: 8500, Scope: "all", AllowStaff: false, Active: true}
	staffAllowedRule := &DiscountRule{ID: 1, Name: "95折", Kind: "percent", DiscountBPS: 9500, Scope: "all", AllowStaff: true, Active: true}
	custom := &CustomDiscount{Kind: "percent", DiscountBPS: 8000, Scope: "all"}

	if _, err := CalculateCheckout(PricingRequest{Lines: lines, Rule: restrictedRule, ActorRole: ui.RoleStaff}); err == nil {
		t.Fatal("店员不应能使用未授权折扣")
	}
	if _, err := CalculateCheckout(PricingRequest{Lines: lines, Custom: custom, ActorRole: ui.RoleStaff}); err == nil {
		t.Fatal("店员不应能使用自定义折扣")
	}
	if _, err := CalculateCheckout(PricingRequest{Lines: lines, Rule: staffAllowedRule, ActorRole: ui.RoleStaff}); err != nil {
		t.Fatalf("店员应可用 AllowStaff 规则: %v", err)
	}
	for _, role := range []string{ui.RoleManager, ui.RoleBoss} {
		res, err := CalculateCheckout(PricingRequest{Lines: lines, Rule: restrictedRule, ActorRole: role})
		if err != nil || res.AmountCents != 4250 {
			t.Fatalf("%s 应可用受限折扣: res=%+v err=%v", role, res, err)
		}
		res2, err := CalculateCheckout(PricingRequest{Lines: lines, Custom: custom, ActorRole: role})
		if err != nil || res2.AmountCents != 4000 {
			t.Fatalf("%s 应可用自定义折扣: res=%+v err=%v", role, res2, err)
		}
	}
}

func TestCalculateCheckoutPassAndDiscountsAndPoints(t *testing.T) {
	now := time.Now()
	member := &MemberSnapshot{
		ID:                1,
		Name:              "张三",
		TierName:          "黑金会员",
		TierDiscountBPS:   9000, // 9折
		TierScope:         "all",
		TierPointsRateBPS: 15000, // 1.5x
		BalanceCents:      3000,
		Points:            500,
		Active:            true,
		ActivePass: &PassInfo{
			ID:           9,
			PlanName:     "31天畅饮月卡",
			Scope:        "beer",
			BenefitType:  "free_quota",
			DailyLimit:   1,
			MaxML:        500,
			MaxUnitCents: 4800,
			CapMode:      "pay_diff",
			StartsAt:     now.Add(-time.Hour),
			ExpiresAt:    now.AddDate(0, 0, 30),
			Status:       "active",
		},
	}

	lines := []OrderLineInput{
		{ItemID: 1, Kind: "beer", Name: "世涛", UnitCents: 5800, Qty: 1, ML: 330},
		{ItemID: 2, Kind: "beer", Name: "拉格", UnitCents: 3800, Qty: 1, ML: 330},
		{ItemID: 3, Kind: "retail", Name: "薯片", UnitCents: 2000, Qty: 1, ML: 0},
	}

	// 1. 月卡先免高价杯（封顶 4800 补差 1000），剩余余款（1000+3800+2000=6800）享黑金 9 折（折680，剩6120），叠加抹零到元（抹20，剩6100）
	roundRule := &DiscountRule{
		ID: 4, Name: "抹零到元", Kind: "round_down", RoundUnitCents: 100, Scope: "all", AllowStaff: true, StackWithMember: true, Active: true,
	}
	res, err := CalculateCheckout(PricingRequest{
		Lines:      lines,
		Member:     member,
		UsePass:    true,
		Rule:       roundRule,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("CalculateCheckout failed: %v", err)
	}
	if res.GrossCents != 11600 || res.PassCupsUsed != 1 || res.PassDiscountCents != 4800 ||
		res.MemberDiscountCents != 680 || res.ManualDiscountCents != 20 || res.AmountCents != 6100 {
		t.Fatalf("unexpected pricing breakdown: %+v", res)
	}
	sumPaid, sumDisc := 0, 0
	for _, lp := range res.Lines {
		sumPaid += lp.PaidCents
		sumDisc += lp.DiscountCents
	}
	if sumPaid != res.AmountCents || sumDisc != res.DiscountCents {
		t.Fatalf("pro-rata sum mismatch: sumPaid=%d amount=%d sumDisc=%d disc=%d", sumPaid, res.AmountCents, sumDisc, res.DiscountCents)
	}

	// 2. 选择老板请客免单时跳过月卡，不浪费今日免单配额
	compRule := &DiscountRule{ID: 5, Name: "老板请客免单", Kind: "comp", Scope: "all", AllowStaff: false, Active: true}
	compRes, err := CalculateCheckout(PricingRequest{
		Lines:     lines,
		Member:    member,
		UsePass:   true,
		Rule:      compRule,
		ActorRole: ui.RoleBoss,
	})
	if err != nil {
		t.Fatalf("comp failed: %v", err)
	}
	if compRes.PassCupsUsed != 0 || compRes.AmountCents != 0 || compRes.ManualDiscountCents != 11600 {
		t.Fatalf("comp should preserve pass and zero out order: %+v", compRes)
	}

	// 3. block 模式超封顶价不核销世涛，转而核销 3800 的拉格
	memberBlock := *member
	passBlock := *member.ActivePass
	passBlock.CapMode = "block"
	memberBlock.ActivePass = &passBlock
	blockRes, err := CalculateCheckout(PricingRequest{
		Lines:      lines,
		Member:     &memberBlock,
		UsePass:    true,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("block mode failed: %v", err)
	}
	if blockRes.PassCupsUsed != 1 || blockRes.PassDiscountCents != 3800 {
		t.Fatalf("block mode should redeem 3800 lager: %+v", blockRes)
	}

	// 4. 积分抵现 + 储值余额组合补差 + 攒积分
	tierCopy := *member
	tierCopy.ActivePass = nil
	splitRes, err := CalculateCheckout(PricingRequest{
		Lines:      []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "IPA", UnitCents: 10000, Qty: 1, ML: 330}},
		Member:     &tierCopy,
		UsePoints:  true, // 9折后 9000 -> 500分抵500 -> 应付8500
		UseBalance: true, // 余额3000 -> 余额扣3000 + 现金补5500
		PayMethod:  "cash",
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("split pay failed: %v", err)
	}
	if splitRes.AmountCents != 8500 || splitRes.PointsSpent != 500 || splitRes.PointsDiscountCents != 500 ||
		splitRes.BalancePaidCents != 3000 || splitRes.ExternalPaidCents != 5500 || splitRes.PointsEarned != 127 {
		t.Fatalf("unexpected split result: %+v", splitRes)
	}

	// 5. 纯储值模式余额不足必须拦截
	if _, err := CalculateCheckout(PricingRequest{
		Lines:     []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "IPA", UnitCents: 10000, Qty: 1, ML: 330}},
		Member:    &tierCopy,
		PayMethod: "balance",
		ActorRole: ui.RoleStaff,
	}); err == nil {
		t.Fatal("纯储值余额不足时必须拒绝")
	}
}

func TestCalculateCheckoutProRataZeroDrift(t *testing.T) {
	lines := []OrderLineInput{
		{ItemID: 1, Kind: "beer", Name: "A", UnitCents: 3333, Qty: 1, ML: 330},
		{ItemID: 2, Kind: "beer", Name: "B", UnitCents: 4777, Qty: 1, ML: 330},
		{ItemID: 3, Kind: "retail", Name: "C", UnitCents: 1999, Qty: 1, ML: 0},
	}
	rule := &DiscountRule{ID: 1, Name: "87折", Kind: "percent", DiscountBPS: 8700, Scope: "all", AllowStaff: true, Active: true}
	res, err := CalculateCheckout(PricingRequest{Lines: lines, Rule: rule, ActorRole: ui.RoleStaff})
	if err != nil {
		t.Fatal(err)
	}
	sumPaid, sumDisc := 0, 0
	for _, lp := range res.Lines {
		if lp.PaidCents < 0 || lp.PaidCents > lp.GrossCents {
			t.Fatalf("line out of bounds: %+v", lp)
		}
		sumPaid += lp.PaidCents
		sumDisc += lp.DiscountCents
	}
	if sumPaid != res.AmountCents || sumDisc != res.DiscountCents || res.AmountCents+res.DiscountCents != res.GrossCents {
		t.Fatalf("zero-drift invariant violated: %+v sumPaid=%d sumDisc=%d", res, sumPaid, sumDisc)
	}
}

func TestValidateAllowedTapsAndFreeFlowPricing(t *testing.T) {
	norm, err := ValidateAllowedTaps(" 01, 2-5， #08、No.09号 ")
	if err != nil {
		t.Fatalf("ValidateAllowedTaps failed: %v", err)
	}
	if norm != "1,2-5,8,9" {
		t.Fatalf("normalized taps = %q, want 1,2-5,8,9", norm)
	}
	for _, bad := range []string{"6-1", "A1-A2", "0-5", "1-300"} {
		if _, err := ValidateAllowedTaps(bad); err == nil {
			t.Fatalf("ValidateAllowedTaps(%q) should fail", bad)
		}
	}

	if !MatchesAllowedTaps(norm, "01") || !MatchesAllowedTaps(norm, "3") || !MatchesAllowedTaps(norm, "8") {
		t.Fatalf("expected taps 01, 3, 8 to match %q", norm)
	}
	if MatchesAllowedTaps(norm, "6") || MatchesAllowedTaps(norm, "") {
		t.Fatalf("unexpected match for out-of-range or blank tap against %q", norm)
	}
	if !MatchesAllowedTaps("", "") {
		t.Fatal("empty allowed_taps should cover all taps")
	}

	// 直接把畅饮方案当作普通结账折扣传入必须被拒绝
	ffRule := &DiscountRule{ID: 6, Name: "周末畅饮", Kind: "free_flow", FixedCents: 12800, Scope: "beer", AllowStaff: true, Active: true}
	if _, err := CalculateCheckout(PricingRequest{
		Lines:     []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "IPA", TapNo: "1", UnitCents: 4000, Qty: 1, ML: 330}},
		Rule:      ffRule,
		ActorRole: ui.RoleBoss,
	}); err == nil {
		t.Fatal("free_flow rule cannot be applied as post-checkout rule")
	}

	now := time.Now()
	member := &MemberSnapshot{
		ID:              2,
		Name:            "李四",
		TierName:        "黑金会员",
		TierDiscountBPS: 9000,
		TierScope:       "all",
		Active:          true,
		ActivePass: &PassInfo{
			ID:          10,
			PlanName:    "31天月卡",
			Scope:       "beer",
			BenefitType: "free_quota",
			DailyLimit:  1,
			StartsAt:    now.Add(-time.Hour),
			ExpiresAt:   now.AddDate(0, 0, 30),
			Status:      "active",
		},
	}

	ff := &FreeFlowSession{
		ID:             88,
		OrderID:        12,
		RuleName:       "周末畅饮",
		UnitPriceCents: 12800,
		Headcount:      2,
		TotalPaidCents: 25600,
		AllowedTaps:    "1-4",
		MaxUnitCents:   4500,
		Status:         "active",
	}

	lines := []OrderLineInput{
		{ItemID: 1, Kind: "beer", Name: "1号淡艾", TapNo: "01", UnitCents: 3800, Qty: 2, ML: 330},  // 命中畅饮 -> ¥0（不消耗月卡）
		{ItemID: 2, Kind: "beer", Name: "5号酸啤", TapNo: "5", UnitCents: 3500, Qty: 1, ML: 330},   // 超酒头 -> 会员9折（实付3150）
		{ItemID: 3, Kind: "beer", Name: "2号增味世涛", TapNo: "2", UnitCents: 5800, Qty: 1, ML: 330}, // 超单杯限价 -> 触发月卡免单（优先免高价5800）
	}
	res, err := CalculateCheckout(PricingRequest{
		Lines:          lines,
		Member:         member,
		ActiveFreeFlow: ff,
		UsePass:        true,
		ActorRole:      ui.RoleStaff,
		LoyaltyCfg:     settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("CalculateCheckout with FreeFlow failed: %v", err)
	}
	if res.FreeFlowCups != 2 || res.FreeFlowDiscountCents != 7600 ||
		res.PassCupsUsed != 1 || res.PassDiscountCents != 5800 ||
		res.MemberDiscountCents != 350 || res.AmountCents != 3150 {
		t.Fatalf("unexpected FreeFlow mixed checkout: %+v", res)
	}
	if !res.Lines[0].FreeFlowCovered || res.Lines[0].PaidCents != 0 ||
		res.Lines[1].FreeFlowCovered || res.Lines[1].PaidCents != 3150 ||
		res.Lines[2].FreeFlowCovered || res.Lines[2].PassRedeemedQty != 1 || res.Lines[2].PaidCents != 0 {
		t.Fatalf("unexpected FreeFlow line breakdown: %+v", res.Lines)
	}

	// 若未绑定月卡，超单杯限价与超酒头啤酒均正常计价并享会员 9 折（3500+5800=9300 -> 折930 -> 实付8370）
	noPassMember := *member
	noPassMember.ActivePass = nil
	resNoPass, err := CalculateCheckout(PricingRequest{
		Lines:          lines,
		Member:         &noPassMember,
		ActiveFreeFlow: ff,
		ActorRole:      ui.RoleStaff,
		LoyaltyCfg:     settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("CalculateCheckout without pass failed: %v", err)
	}
	if resNoPass.FreeFlowCups != 2 || resNoPass.FreeFlowDiscountCents != 7600 ||
		resNoPass.MemberDiscountCents != 930 || resNoPass.AmountCents != 8370 {
		t.Fatalf("unexpected FreeFlow no-pass checkout: %+v", resNoPass)
	}

	// 次日 07:00 营业日截止之后，畅饮会话失效，不再免单
	ffTimed := *ff
	ffTimed.StartedAt = now.Add(-2 * time.Hour)
	ffTimed.ExpiresAt = now.Add(time.Minute)
	if !ffTimed.IsActiveAt(now) || ffTimed.IsExpiredAt(now) {
		t.Fatalf("expected active before ExpiresAt")
	}
	expiredAt := ffTimed.ExpiresAt
	if ffTimed.IsActiveAt(expiredAt) || !ffTimed.IsExpiredAt(expiredAt) {
		t.Fatalf("expected expired at ExpiresAt boundary")
	}
	resExpired, err := CalculateCheckout(PricingRequest{
		Lines:          lines[:1], // 2 杯 3800 = 7600
		ActiveFreeFlow: &ffTimed,
		Now:            expiredAt,
		ActorRole:      ui.RoleStaff,
		LoyaltyCfg:     settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("CalculateCheckout after FreeFlow expiry failed: %v", err)
	}
	if resExpired.FreeFlowCups != 0 || resExpired.FreeFlowDiscountCents != 0 || resExpired.AmountCents != 7600 {
		t.Fatalf("expired free-flow should charge full price: %+v", resExpired)
	}
}

func TestHybridPassQuotaVsDiscountSavedAndPoints(t *testing.T) {
	now := time.Now()
	member := &MemberSnapshot{
		ID:                7,
		Name:              "混合卡会员",
		TierPointsRateBPS: 15000,
		Active:            true,
		ActivePass: &PassInfo{
			ID:          21,
			PlanName:    "混合月卡",
			Scope:       "all",
			BenefitType: "hybrid",
			DailyLimit:  1,
			DiscountBPS: 9000, // 其余 9 折
			StartsAt:    now.Add(-time.Hour),
			ExpiresAt:   now.AddDate(0, 0, 30),
			Status:      "active",
		},
	}
	lines := []OrderLineInput{
		{ItemID: 1, Kind: "beer", Name: "世涛", UnitCents: 5000, Qty: 1, ML: 330},
		{ItemID: 2, Kind: "retail", Name: "坚果", UnitCents: 3000, Qty: 1, ML: 0},
	}
	res, err := CalculateCheckout(PricingRequest{
		Lines:      lines,
		Member:     member,
		UsePass:    true,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 5000 免 1 杯（配额省 5000），剩余 3000 打 9 折（包月省 300），总 PassDiscount=5300，QuotaSaved=5000
	if res.PassQuotaSavedCents != 5000 || res.PassDiscountCents != 5300 || res.AmountCents != 2700 {
		t.Fatalf("hybrid pass savings mismatch: %+v", res)
	}
	if got := ComputeEarnedPoints(12800, member, settings.DefaultLoyaltyConfig()); got != 192 {
		t.Fatalf("ComputeEarnedPoints(12800, 1.5x) = %d, want 192", got)
	}
}

func TestDiscountBPSLabel(t *testing.T) {
	cases := []struct {
		bps  int
		want string
	}{
		{bps: 100, want: "0.1折"},
		{bps: 500, want: "0.5折"},
		{bps: 900, want: "0.9折"},
		{bps: 9000, want: "9折"},
		{bps: 9500, want: "95折"},
		{bps: 9550, want: "9.55折"},
		{bps: 0, want: "免单"},
		{bps: 10000, want: "无折扣"},
	}
	for _, tc := range cases {
		if got := DiscountBPSLabel(tc.bps); got != tc.want {
			t.Fatalf("DiscountBPSLabel(%d) = %q, 期望 %q", tc.bps, got, tc.want)
		}
	}
}

func TestRoundDownNeverZeroesSmallBills(t *testing.T) {
	rule := &DiscountRule{
		ID:             10,
		Name:           "抹零到十元",
		Kind:           "round_down",
		RoundUnitCents: 1000,
		Scope:          "all",
		AllowStaff:     true,
		Active:         true,
	}
	cases := []struct {
		name       string
		unitCents  int
		wantManual int
		wantAmount int
		wantLabel  string
	}{
		{name: "低于抹零单位不抹零", unitCents: 800, wantManual: 0, wantAmount: 800, wantLabel: ""},
		{name: "等于抹零单位不抹零", unitCents: 1000, wantManual: 0, wantAmount: 1000, wantLabel: ""},
		{name: "高于抹零单位抹到整倍", unitCents: 1250, wantManual: 250, wantAmount: 1000, wantLabel: "抹零到十元"},
		{name: "高于抹零单位的整倍数不抹零", unitCents: 2000, wantManual: 0, wantAmount: 2000, wantLabel: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := CalculateCheckout(PricingRequest{
				Lines:      []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "拉格", UnitCents: tc.unitCents, Qty: 1, ML: 330}},
				Rule:       rule,
				ActorRole:  ui.RoleStaff,
				LoyaltyCfg: settings.DefaultLoyaltyConfig(),
			})
			if err != nil {
				t.Fatalf("CalculateCheckout(%d) 意外失败: %v", tc.unitCents, err)
			}
			if res.ManualDiscountCents != tc.wantManual || res.AmountCents != tc.wantAmount || res.DiscountLabel != tc.wantLabel {
				t.Fatalf("抹零结果不符(原价=%d): got manual=%d amount=%d label=%q, 期望 manual=%d amount=%d label=%q",
					tc.unitCents, res.ManualDiscountCents, res.AmountCents, res.DiscountLabel,
					tc.wantManual, tc.wantAmount, tc.wantLabel)
			}
		})
	}

	// 叠加会员折后金额落入 <= RoundUnitCents 时，抹零同样不能把订单清零
	stackRule := *rule
	stackRule.StackWithMember = true
	member := &MemberSnapshot{
		ID:              1,
		Name:            "九折会员",
		TierName:        "黑金会员",
		TierDiscountBPS: 9000,
		TierScope:       "all",
		Active:          true,
	}
	res, err := CalculateCheckout(PricingRequest{
		Lines:      []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "拉格", UnitCents: 1050, Qty: 1, ML: 330}},
		Member:     member,
		Rule:       &stackRule,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("叠加会员折抹零失败: %v", err)
	}
	if res.MemberDiscountCents != 105 || res.ManualDiscountCents != 0 || res.AmountCents != 945 {
		t.Fatalf("会员折后金额不足抹零单位不应被清零: got=%+v", res)
	}
}

func TestCalculateCheckoutEnforcesPassActiveWindow(t *testing.T) {
	now := time.Date(2026, 6, 15, 20, 0, 0, 0, time.UTC)
	lines := []OrderLineInput{
		{ItemID: 1, Kind: "beer", Name: "IPA", UnitCents: 5000, Qty: 1, ML: 330},
		{ItemID: 2, Kind: "retail", Name: "花生", UnitCents: 3000, Qty: 1, ML: 0},
	}

	passTypes := []struct {
		name        string
		benefitType string
		dailyLimit  int
		discountBPS int
	}{
		{name: "free_quota", benefitType: "free_quota", dailyLimit: 2, discountBPS: 10000},
		{name: "discount", benefitType: "discount", dailyLimit: 0, discountBPS: 8500},
		{name: "hybrid", benefitType: "hybrid", dailyLimit: 1, discountBPS: 8500},
	}
	invalidStates := []struct {
		name      string
		startsAt  time.Time
		expiresAt time.Time
		status    string
	}{
		{name: "刚过期边界", startsAt: now.Add(-24 * time.Hour), expiresAt: now, status: "active"},
		{name: "已过期", startsAt: now.Add(-48 * time.Hour), expiresAt: now.Add(-time.Minute), status: "active"},
		{name: "待生效续费卡", startsAt: now.Add(time.Minute), expiresAt: now.Add(30 * 24 * time.Hour), status: "active"},
		{name: "已作废", startsAt: now.Add(-time.Hour), expiresAt: now.Add(24 * time.Hour), status: "revoked"},
	}

	for _, pt := range passTypes {
		// 对照组：处于生效期时应能触发月卡优惠
		activeMember := &MemberSnapshot{
			ID:     1,
			Name:   "生效测试会员",
			Active: true,
			ActivePass: &PassInfo{
				ID:          100,
				PlanName:    "测试月卡",
				Scope:       "all",
				BenefitType: pt.benefitType,
				DailyLimit:  pt.dailyLimit,
				DiscountBPS: pt.discountBPS,
				StartsAt:    now.Add(-time.Hour),
				ExpiresAt:   now.Add(24 * time.Hour),
				Status:      "active",
			},
		}
		ctrl, err := CalculateCheckout(PricingRequest{
			Lines:      lines,
			Member:     activeMember,
			Now:        now,
			UsePass:    true,
			ActorRole:  ui.RoleStaff,
			LoyaltyCfg: settings.DefaultLoyaltyConfig(),
		})
		if err != nil {
			t.Fatalf("%s 对照组算价失败: %v", pt.name, err)
		}
		if ctrl.PassDiscountCents <= 0 {
			t.Fatalf("%s 生效月卡对照组应产生月卡优惠，实际=%+v", pt.name, ctrl)
		}

		for _, st := range invalidStates {
			t.Run(pt.name+"/"+st.name, func(t *testing.T) {
				member := &MemberSnapshot{
					ID:     1,
					Name:   "失效测试会员",
					Active: true,
					ActivePass: &PassInfo{
						ID:          101,
						PlanName:    "测试月卡",
						Scope:       "all",
						BenefitType: pt.benefitType,
						DailyLimit:  pt.dailyLimit,
						DiscountBPS: pt.discountBPS,
						StartsAt:    st.startsAt,
						ExpiresAt:   st.expiresAt,
						Status:      st.status,
					},
				}
				res, err := CalculateCheckout(PricingRequest{
					Lines:      lines,
					Member:     member,
					Now:        now,
					UsePass:    true,
					ActorRole:  ui.RoleStaff,
					LoyaltyCfg: settings.DefaultLoyaltyConfig(),
				})
				if err != nil {
					t.Fatalf("CalculateCheckout 失败: %v", err)
				}
				if res.PassDiscountCents != 0 || res.PassQuotaSavedCents != 0 || res.PassCupsUsed != 0 ||
					res.MemberPassID != nil || res.AmountCents != 8000 || res.DiscountLabel != "" {
					t.Fatalf("非生效状态月卡(%s/%s)不得生效: got=%+v", pt.name, st.name, res)
				}
			})
		}
	}
}

func TestCalculateCheckoutScopedComp(t *testing.T) {
	now := time.Date(2026, 6, 15, 20, 0, 0, 0, time.UTC)
	compRetail := &DiscountRule{
		ID:         5,
		Name:       "零售免单",
		Kind:       "comp",
		Scope:      "retail",
		AllowStaff: false,
		Active:     true,
	}
	member := &MemberSnapshot{
		ID:     3,
		Name:   "持卡会员",
		Active: true,
		ActivePass: &PassInfo{
			ID:          30,
			PlanName:    "啤酒月卡",
			Scope:       "beer",
			BenefitType: "free_quota",
			DailyLimit:  1,
			StartsAt:    now.Add(-time.Hour),
			ExpiresAt:   now.Add(24 * time.Hour),
			Status:      "active",
		},
	}

	// 1. 桶装 ¥58 + 零售 ¥20 + 生效啤酒月卡：桶装用月卡免 1 杯，零售由 comp 免单，最终应付 0
	resMixed, err := CalculateCheckout(PricingRequest{
		Lines: []OrderLineInput{
			{ItemID: 1, Kind: "beer", Name: "世涛", UnitCents: 5800, Qty: 1, ML: 330},
			{ItemID: 2, Kind: "retail", Name: "薯片", UnitCents: 2000, Qty: 1, ML: 0},
		},
		Member:     member,
		Now:        now,
		UsePass:    true,
		Rule:       compRetail,
		ActorRole:  ui.RoleBoss,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("限定零售免单混合算价失败: %v", err)
	}
	if resMixed.PassCupsUsed != 1 || resMixed.PassDiscountCents != 5800 ||
		resMixed.ManualDiscountCents != 2000 || resMixed.AmountCents != 0 || resMixed.DiscountCents != 7800 {
		t.Fatalf("限定零售免单混合结果不符: got=%+v", resMixed)
	}
	if resMixed.DiscountLabel != "啤酒月卡免1杯 + 零售免单" {
		t.Fatalf("混合优惠文案 = %q, 期望 %q", resMixed.DiscountLabel, "啤酒月卡免1杯 + 零售免单")
	}

	// 2. 仅桶装 ¥58 且无月卡：零售免单不命中，原价实付且不误标免单规则名
	resBeerOnly, err := CalculateCheckout(PricingRequest{
		Lines:      []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "世涛", UnitCents: 5800, Qty: 1, ML: 330}},
		Now:        now,
		Rule:       compRetail,
		ActorRole:  ui.RoleBoss,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("仅桶装搭配零售免单算价失败: %v", err)
	}
	if resBeerOnly.AmountCents != 5800 || resBeerOnly.ManualDiscountCents != 0 || resBeerOnly.DiscountLabel != "" {
		t.Fatalf("未命中范围的 comp 不应减价或打标签: got=%+v", resBeerOnly)
	}
}

func TestCalculateCheckoutPointsRedeemNoOvercharge(t *testing.T) {
	cases := []struct {
		name         string
		redeemRate   int
		maxPct       int
		points       int
		subtotal     int
		wantPtsSpent int
		wantPtsDisc  int
		wantAmount   int
	}{
		{
			name:         "低汇率下按封顶整分扣减不多扣积分",
			redeemRate:   10,
			maxPct:       50,
			points:       100,
			subtotal:     102,
			wantPtsSpent: 5,
			wantPtsDisc:  50,
			wantAmount:   52,
		},
		{
			name:         "1分抵1元但封顶不足1元不扣分",
			redeemRate:   1,
			maxPct:       50,
			points:       10,
			subtotal:     10,
			wantPtsSpent: 0,
			wantPtsDisc:  0,
			wantAmount:   10,
		},
		{
			name:         "高汇率仅扣精确所需积分不浪费余分",
			redeemRate:   300,
			maxPct:       50,
			points:       5,
			subtotal:     20,
			wantPtsSpent: 3,
			wantPtsDisc:  1,
			wantAmount:   19,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := settings.LoyaltyConfig{
				PointsPerYuan:    1,
				PointsRedeemRate: tc.redeemRate,
				PointsMaxPct:     tc.maxPct,
			}
			member := &MemberSnapshot{
				ID:     1,
				Name:   "积分会员",
				Points: tc.points,
				Active: true,
			}
			res, err := CalculateCheckout(PricingRequest{
				Lines:      []OrderLineInput{{ItemID: 1, Kind: "retail", Name: "小食", UnitCents: tc.subtotal, Qty: 1}},
				Member:     member,
				UsePoints:  true,
				ActorRole:  ui.RoleStaff,
				LoyaltyCfg: cfg,
			})
			if err != nil {
				t.Fatalf("CalculateCheckout 失败: %v", err)
			}
			if res.PointsSpent != tc.wantPtsSpent || res.PointsDiscountCents != tc.wantPtsDisc || res.AmountCents != tc.wantAmount {
				t.Fatalf("积分抵现不符: got spent=%d disc=%d amount=%d, 期望 spent=%d disc=%d amount=%d",
					res.PointsSpent, res.PointsDiscountCents, res.AmountCents,
					tc.wantPtsSpent, tc.wantPtsDisc, tc.wantAmount)
			}
		})
	}
}

func TestFreeFlowLabelAvoidsStuttering(t *testing.T) {
	now := time.Date(2026, 6, 15, 20, 0, 0, 0, time.UTC)
	lines := []OrderLineInput{
		{ItemID: 1, Kind: "beer", Name: "拉格", TapNo: "1", UnitCents: 3800, Qty: 2, ML: 330},
	}

	cases := []struct {
		ruleName  string
		wantLabel string
	}{
		{ruleName: "精酿畅饮", wantLabel: "精酿畅饮记账2杯"},
		{ruleName: "周五特惠", wantLabel: "周五特惠畅饮记账2杯"},
	}
	for _, tc := range cases {
		ff := &FreeFlowSession{
			ID:             9,
			OrderID:        1,
			RuleName:       tc.ruleName,
			UnitPriceCents: 12800,
			Headcount:      1,
			TotalPaidCents: 12800,
			Status:         "active",
			StartedAt:      now.Add(-time.Hour),
			ExpiresAt:      now.Add(4 * time.Hour),
		}
		res, err := CalculateCheckout(PricingRequest{
			Lines:          lines,
			ActiveFreeFlow: ff,
			Now:            now,
			ActorRole:      ui.RoleStaff,
			LoyaltyCfg:     settings.DefaultLoyaltyConfig(),
		})
		if err != nil {
			t.Fatalf("畅饮算价失败(%s): %v", tc.ruleName, err)
		}
		if res.DiscountLabel != tc.wantLabel {
			t.Fatalf("畅饮标签(%s) = %q, 期望 %q", tc.ruleName, res.DiscountLabel, tc.wantLabel)
		}
	}
}

func TestCalcPassRecognizedCentsZeroDriftAndBounds(t *testing.T) {
	// 1. 31 天每日 1 杯月卡 ¥299（29900 分），逐杯核销 31 次精确累计 29900 无尾差，第 32 杯归 0
	totalRec := 0
	for used := 0; used < 31; used++ {
		delta := CalcPassRecognizedCents(29900, 0, 1, 31, used, 1, totalRec)
		if delta != 964 && delta != 965 {
			t.Fatalf("第 %d 杯折算额异常: got=%d", used+1, delta)
		}
		totalRec += delta
	}
	if totalRec != 29900 {
		t.Fatalf("31 杯累计折算总额 = %d, 期望精确 29900", totalRec)
	}
	if extra := CalcPassRecognizedCents(29900, 0, 1, 31, 31, 1, totalRec); extra != 0 {
		t.Fatalf("满额后再次核销应返回 0, got=%d", extra)
	}

	// 2. 固定总次数卡（totalLimit=10，售价 ¥199），分批多杯核销（2+3+5=10）精确累计 19900
	rec2 := 0
	used2 := 0
	for _, cups := range []int{2, 3, 5} {
		d := CalcPassRecognizedCents(19900, 10, 2, 31, used2, cups, rec2)
		rec2 += d
		used2 += cups
	}
	if rec2 != 19900 {
		t.Fatalf("总限次卡分批累计 = %d, 期望 19900", rec2)
	}

	// 3. 单次超限核销封顶至售价余值
	if d := CalcPassRecognizedCents(10000, 10, 5, 31, 8, 5, 8000); d != 2000 {
		t.Fatalf("超限单批封顶余值 = %d, 期望 2000", d)
	}

	// 4. totalLimit=0 且 dailyLimit=0 时分母兜底为 1，首杯确认全价，后续返回 0
	if d := CalcPassRecognizedCents(9900, 0, 0, 31, 0, 1, 0); d != 9900 {
		t.Fatalf("无限次分母兜底首杯 = %d, 期望 9900", d)
	}
	if d := CalcPassRecognizedCents(9900, 0, 0, 31, 1, 1, 9900); d != 0 {
		t.Fatalf("无限次分母兜底次杯 = %d, 期望 0", d)
	}

	// 5. 异常/边界输入（0元卡、0杯、已确认满额）均返回 0
	if d := CalcPassRecognizedCents(0, 10, 1, 31, 0, 1, 0); d != 0 {
		t.Fatalf("0 元卡应返回 0, got=%d", d)
	}
	if d := CalcPassRecognizedCents(10000, 10, 1, 31, 0, 0, 0); d != 0 {
		t.Fatalf("0 杯应返回 0, got=%d", d)
	}
	if d := CalcPassRecognizedCents(10000, 10, 1, 31, 5, 1, 10000); d != 0 {
		t.Fatalf("已满额应返回 0, got=%d", d)
	}
}

func TestCalculateCheckoutOncePerOrder(t *testing.T) {
	lines := []OrderLineInput{{ItemID: 1, Kind: "beer", Name: "IPA", UnitCents: 5000, Qty: 1, ML: 330}}
	onceRule := &DiscountRule{
		ID:           42,
		Name:         "首单立减10元",
		Kind:         "fixed",
		FixedCents:   1000,
		Scope:        "all",
		AllowStaff:   true,
		OncePerOrder: true,
		Active:       true,
	}

	// 首次使用成功
	res, err := CalculateCheckout(PricingRequest{
		Lines:       lines,
		Rule:        onceRule,
		UsedRuleIDs: map[int64]bool{99: true},
		ActorRole:   ui.RoleStaff,
		LoyaltyCfg:  settings.DefaultLoyaltyConfig(),
	})
	if err != nil || res.AmountCents != 4000 || res.ManualDiscountCents != 1000 {
		t.Fatalf("首次使用 OncePerOrder 规则应成功: res=%+v err=%v", res, err)
	}

	// 同单再次使用同一 OncePerOrder 规则必须返回明确错误
	if _, err := CalculateCheckout(PricingRequest{
		Lines:       lines,
		Rule:        onceRule,
		UsedRuleIDs: map[int64]bool{42: true},
		ActorRole:   ui.RoleStaff,
		LoyaltyCfg:  settings.DefaultLoyaltyConfig(),
	}); err == nil {
		t.Fatal("本单已使用过的 OncePerOrder 规则必须被拒绝")
	}

	// OncePerOrder=false 规则可同单重复使用
	repeatRule := *onceRule
	repeatRule.OncePerOrder = false
	res2, err := CalculateCheckout(PricingRequest{
		Lines:       lines,
		Rule:        &repeatRule,
		UsedRuleIDs: map[int64]bool{42: true},
		ActorRole:   ui.RoleStaff,
		LoyaltyCfg:  settings.DefaultLoyaltyConfig(),
	})
	if err != nil || res2.AmountCents != 4000 {
		t.Fatalf("非 OncePerOrder 规则应允许重复使用: res=%+v err=%v", res2, err)
	}
}

func TestCalculateCheckoutScopedRulePreservesUncoveredMemberDiscount(t *testing.T) {
	member := &MemberSnapshot{
		ID:              1,
		Name:            "黑金老客",
		TierName:        "黑金会员",
		TierDiscountBPS: 9000, // 全场 9 折
		TierScope:       "all",
		Active:          true,
	}
	mixedLines := []OrderLineInput{
		{ItemID: 1, Kind: "beer", Name: "世涛", UnitCents: 10000, Qty: 1, ML: 330},
		{ItemID: 2, Kind: "retail", Name: "牛肉干", UnitCents: 4000, Qty: 1},
	}

	// 1. 仅零售立减 ¥5：零售减 500 -> 3500；未覆盖的桶装啤酒保留黑金 9 折（减 1000 -> 9000），合计 12500
	retailFixed := &DiscountRule{
		ID: 11, Name: "零售立减5元", Kind: "fixed", FixedCents: 500, Scope: "retail", AllowStaff: true, Active: true,
	}
	res1, err := CalculateCheckout(PricingRequest{
		Lines:      mixedLines,
		Member:     member,
		Rule:       retailFixed,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("局部固定立减算价失败: %v", err)
	}
	if res1.ManualDiscountCents != 500 || res1.MemberDiscountCents != 1000 || res1.AmountCents != 12500 ||
		res1.Lines[0].PaidCents != 9000 || res1.Lines[1].PaidCents != 3500 {
		t.Fatalf("局部固定立减应保留未覆盖品类的会员折: got=%+v lines=%+v", res1, res1.Lines)
	}

	// 2. 仅零售免单 comp：零售免 4000 -> 0；未覆盖的桶装啤酒仍享黑金 9 折（9000）
	retailComp := &DiscountRule{
		ID: 12, Name: "小食免单", Kind: "comp", Scope: "retail", AllowStaff: false, Active: true,
	}
	res2, err := CalculateCheckout(PricingRequest{
		Lines:      mixedLines,
		Member:     member,
		Rule:       retailComp,
		ActorRole:  ui.RoleBoss,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("局部 comp 算价失败: %v", err)
	}
	if res2.ManualDiscountCents != 4000 || res2.MemberDiscountCents != 1000 || res2.AmountCents != 9000 {
		t.Fatalf("局部 comp 应保留未覆盖桶装的会员折: got=%+v", res2)
	}

	// 3. 仅点啤酒却误选零售规则：规则未命中（DiscountRuleID 置空、手工折 0），啤酒仍享完整黑金 9 折
	res3, err := CalculateCheckout(PricingRequest{
		Lines:      mixedLines[:1],
		Member:     member,
		Rule:       retailFixed,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("未命中局部规则算价失败: %v", err)
	}
	if res3.ManualDiscountCents != 0 || res3.DiscountRuleID != nil || res3.MemberDiscountCents != 1000 || res3.AmountCents != 9000 {
		t.Fatalf("未命中的局部规则不应剥夺会员折或占用 DiscountRuleID: got=%+v", res3)
	}

	// 4. 仅桶装自定义 85 折：桶装折 1500，未覆盖零售保留黑金 9 折（折 400），实付 12100
	res4, err := CalculateCheckout(PricingRequest{
		Lines:      mixedLines,
		Member:     member,
		Custom:     &CustomDiscount{Kind: "percent", DiscountBPS: 8500, Scope: "beer"},
		ActorRole:  ui.RoleManager,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("局部自定义折扣算价失败: %v", err)
	}
	if res4.ManualDiscountCents != 1500 || res4.MemberDiscountCents != 400 || res4.AmountCents != 12100 {
		t.Fatalf("局部自定义折扣应保留零售会员折: got=%+v", res4)
	}

	// 5. 全场规则仍与会员折互斥，不折上折
	allRule := &DiscountRule{
		ID: 13, Name: "全场85折", Kind: "percent", DiscountBPS: 8500, Scope: "all", AllowStaff: true, Active: true,
	}
	res5, err := CalculateCheckout(PricingRequest{
		Lines:      mixedLines,
		Member:     member,
		Rule:       allRule,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: settings.DefaultLoyaltyConfig(),
	})
	if err != nil {
		t.Fatalf("全场规则算价失败: %v", err)
	}
	if res5.MemberDiscountCents != 0 || res5.ManualDiscountCents != 2100 || res5.AmountCents != 11900 {
		t.Fatalf("全场规则不应与会员折叠加: got=%+v", res5)
	}
}

func TestCalculateCheckoutPointsRedeemNonDivisibleRateCeiling(t *testing.T) {
	// 150 分抵 1 元：maxByPct=1 分需要 ceil(1*150/100)=2 分，向上取整后不再丢失 1 分抵扣额
	cfg := settings.LoyaltyConfig{
		PointsPerYuan:    1,
		PointsRedeemRate: 150,
		PointsMaxPct:     50,
	}
	member := &MemberSnapshot{ID: 1, Name: "高汇率积分客", Points: 1000, Active: true}

	res1, err := CalculateCheckout(PricingRequest{
		Lines:      []OrderLineInput{{ItemID: 1, Kind: "retail", Name: "测试", UnitCents: 2, Qty: 1}},
		Member:     member,
		UsePoints:  true,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: cfg,
	})
	if err != nil {
		t.Fatalf("CalculateCheckout(2分) 失败: %v", err)
	}
	if res1.PointsDiscountCents != 1 || res1.PointsSpent != 2 || res1.AmountCents != 1 {
		t.Fatalf("150分汇率抵1分结果不符: got=%+v", res1)
	}

	res2, err := CalculateCheckout(PricingRequest{
		Lines:      []OrderLineInput{{ItemID: 1, Kind: "retail", Name: "测试", UnitCents: 1002, Qty: 1}},
		Member:     member,
		UsePoints:  true,
		ActorRole:  ui.RoleStaff,
		LoyaltyCfg: cfg,
	})
	if err != nil {
		t.Fatalf("CalculateCheckout(1002分) 失败: %v", err)
	}
	if res2.PointsDiscountCents != 501 || res2.PointsSpent != 752 || res2.AmountCents != 501 {
		t.Fatalf("150分汇率抵501分结果不符: got=%+v", res2)
	}
}

func TestRoundPrincipalDelta(t *testing.T) {
	cases := []struct {
		principal, balance, spend, want int
	}{
		{500, 1000, 1, 1},   // 0.5 四舍五入为 1，消除高频小额消费向下截断为 0 的漂移
		{500, 1000, 33, 17}, // 16.5 -> 17
		{1000, 1000, 333, 333},
		{1000, 1000, 1000, 1000},
		{300, 1000, 1000, 300},
		{0, 1000, 500, 0},
		{900, 1000, 200, 180},
	}
	for _, tc := range cases {
		got := roundPrincipalDelta(tc.principal, tc.balance, tc.spend)
		if got != tc.want {
			t.Fatalf("roundPrincipalDelta(%d,%d,%d) = %d, want %d", tc.principal, tc.balance, tc.spend, got, tc.want)
		}
		remBal := tc.balance - tc.spend
		remPrin := tc.principal - got
		if remPrin < 0 || remPrin > remBal {
			t.Fatalf("不变量破坏: remPrin=%d remBal=%d", remPrin, remBal)
		}
	}
}
