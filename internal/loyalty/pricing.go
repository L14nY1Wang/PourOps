package loyalty

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/ui"
)

// DiscountBPSLabel 将万分比折率格式化为中文折扣文案（如 9500 -> 95折，9000 -> 9折，900 -> 0.9折）。
func DiscountBPSLabel(bps int) string {
	switch {
	case bps <= 0:
		return "免单"
	case bps >= 10000:
		return "无折扣"
	case bps%1000 == 0:
		return strconv.Itoa(bps/1000) + "折"
	case bps >= 1000 && bps%100 == 0:
		return strconv.Itoa(bps/100) + "折"
	default:
		return strconv.FormatFloat(float64(bps)/1000, 'f', -1, 64) + "折"
	}
}

// ScopeLabel 返回适用范围的中文标签。
func ScopeLabel(scope string) string {
	switch strings.TrimSpace(scope) {
	case "beer":
		return "仅桶装"
	case "retail":
		return "仅零售"
	default:
		return "全场"
	}
}

// BenefitTypeLabel 返回月卡类型中文标签。
func BenefitTypeLabel(t string) string {
	switch strings.TrimSpace(t) {
	case "discount":
		return "包月折扣"
	case "hybrid":
		return "免单+折扣"
	default:
		return "配额免单"
	}
}

// DiscountKindLabel 返回折扣类型中文标签。
func DiscountKindLabel(k string) string {
	switch strings.TrimSpace(k) {
	case "percent":
		return "百分比折扣"
	case "fixed":
		return "立减金额"
	case "round_down":
		return "抹零"
	case "comp":
		return "全额免单"
	case "free_flow":
		return "畅饮（先收费）"
	default:
		return k
	}
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// NormalizeTapToken 标准化单个酒头号（去前缀 #/No.、去尾部 号、大写字母、纯数字去前导零）。
func NormalizeTapToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for {
		trimmed := s
		trimmed = strings.TrimPrefix(trimmed, "#")
		if len(trimmed) >= 3 && strings.EqualFold(trimmed[:3], "no.") {
			trimmed = trimmed[3:]
		}
		trimmed = strings.TrimSuffix(trimmed, "号")
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == s {
			break
		}
		s = trimmed
	}
	if s == "" {
		return ""
	}
	s = strings.ToUpper(s)
	if isAllASCIIDigits(s) {
		if n, err := strconv.Atoi(s); err == nil {
			return strconv.Itoa(n)
		}
	}
	return s
}

func splitRawTapParts(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	replacer := strings.NewReplacer("~", "-", "～", "-", "—", "-", "–", "-")
	s = replacer.Replace(s)
	for strings.Contains(s, " -") || strings.Contains(s, "- ") {
		s = strings.ReplaceAll(s, " -", "-")
		s = strings.ReplaceAll(s, "- ", "-")
	}
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == '，' || r == '、' || r == ';' || r == '；' || unicode.IsSpace(r)
	})
}

// ValidateAllowedTaps 解析、校验并规范化畅饮允许的酒头号列表（支持 1-6 与 1,3,5,A1）；留空表示不限酒头。
func ValidateAllowedTaps(raw string) (string, error) {
	parts := splitRawTapParts(raw)
	if len(parts) == 0 {
		return "", nil
	}
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.Contains(part, "-") {
			leftRaw, rightRaw, _ := strings.Cut(part, "-")
			if strings.Contains(rightRaw, "-") {
				return "", platform.UserErr("酒头范围格式有误（如 1-6）")
			}
			left := NormalizeTapToken(leftRaw)
			right := NormalizeTapToken(rightRaw)
			if !isAllASCIIDigits(left) || !isAllASCIIDigits(right) {
				return "", platform.UserErr("酒头范围格式需为数字区间（如 1-6）")
			}
			a, errA := strconv.Atoi(left)
			b, errB := strconv.Atoi(right)
			if errA != nil || errB != nil || a < 1 || b > 999 || a > b || b-a > 200 {
				return "", platform.UserErr("酒头区间需在 1–999 且起止合理（单段跨度不超过 200）")
			}
			tok := fmt.Sprintf("%d-%d", a, b)
			if !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
			continue
		}
		tok := NormalizeTapToken(part)
		if tok == "" {
			continue
		}
		if utf8.RuneCountInString(tok) > 16 {
			return "", platform.UserErr("单个酒头编号过长（最多 16 字）")
		}
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	if len(out) == 0 {
		return "", nil
	}
	return strings.Join(out, ","), nil
}

// MatchesAllowedTaps 判断指定酒头号是否落在畅饮限制内；allowedTaps 为空表示不限制酒头。
func MatchesAllowedTaps(allowedTaps, tapNo string) bool {
	parts := splitRawTapParts(allowedTaps)
	if len(parts) == 0 {
		return true
	}
	target := NormalizeTapToken(tapNo)
	if target == "" {
		return false
	}
	targetNum := -1
	if isAllASCIIDigits(target) {
		if n, err := strconv.Atoi(target); err == nil {
			targetNum = n
		}
	}
	for _, part := range parts {
		if leftRaw, rightRaw, ok := strings.Cut(part, "-"); ok {
			left := NormalizeTapToken(leftRaw)
			right := NormalizeTapToken(rightRaw)
			if isAllASCIIDigits(left) && isAllASCIIDigits(right) && targetNum >= 0 {
				lo, errLo := strconv.Atoi(left)
				hi, errHi := strconv.Atoi(right)
				if errLo == nil && errHi == nil && targetNum >= lo && targetNum <= hi {
					return true
				}
			}
			continue
		}
		if NormalizeTapToken(part) == target {
			return true
		}
	}
	return false
}

func scopeMatches(scope, kind string) bool {
	switch strings.TrimSpace(scope) {
	case "beer":
		return kind == "beer"
	case "retail":
		return kind == "retail"
	default:
		return true
	}
}

// CanCustomDiscount 判断角色是否允许自定义打折、立减或使用受限折扣。
func CanCustomDiscount(role string) bool {
	return role == ui.RoleBoss || role == ui.RoleManager
}

// PassInfo 表示会员当前持有的一张月卡快照及其本日/总计核销进度。
type PassInfo struct {
	ID              int64
	MemberID        int64
	PlanID          *int64
	PlanName        string
	Scope           string // beer | all
	BenefitType     string // free_quota | discount | hybrid
	DailyLimit      int
	TotalLimit      int
	MaxML           int
	MaxUnitCents    int
	CapMode         string // pay_diff | block
	DiscountBPS     int
	PriceCents      int
	PayMethod       string
	StartsAt        time.Time
	ExpiresAt       time.Time
	DurationDays    int
	RecognizedCents int
	RefundCents     int
	RefundedAt      *time.Time
	RefundNote      string
	UsedTotal       int
	UsedToday       int
	Status          string // active | revoked
	Actor           string
	Note            string
	CreatedAt       time.Time
}

func (p PassInfo) HasFreeQuota() bool {
	return p.BenefitType == "free_quota" || p.BenefitType == "hybrid"
}

func (p PassInfo) HasDiscount() bool {
	return (p.BenefitType == "discount" || p.BenefitType == "hybrid") && p.DiscountBPS > 0 && p.DiscountBPS < 10000
}

func (p PassInfo) RemainingValueCents() int {
	return max(p.PriceCents-p.RecognizedCents, 0)
}

func (p PassInfo) RecognizedText() string { return platform.PriceText(p.RecognizedCents) }
func (p PassInfo) RefundText() string     { return platform.PriceText(p.RefundCents) }
func (p PassInfo) RefundedText() string   { return platform.DateTimeText(p.RefundedAt) }

// IsUsableAt 判断月卡在指定时刻是否生效且仍有可用权益（尚有当日免杯配额或带包月折扣）。
func (p PassInfo) IsUsableAt(now time.Time) bool {
	if !p.IsActiveAt(now) {
		return false
	}
	if p.HasFreeQuota() && p.RemainingToday() > 0 {
		return true
	}
	return p.HasDiscount()
}

// RemainingToday 返回该月卡当前营业日还能核销的免单杯数（无每日限制且有总次数时返回剩余总次数）。
func (p PassInfo) RemainingToday() int {
	if p.Status != "active" || !p.HasFreeQuota() {
		return 0
	}
	if p.DailyLimit == 0 && p.TotalLimit == 0 {
		return 0
	}
	rem := -1
	if p.DailyLimit > 0 {
		rem = max(p.DailyLimit-p.UsedToday, 0)
	}
	if p.TotalLimit > 0 {
		totRem := max(p.TotalLimit-p.UsedTotal, 0)
		if rem < 0 || totRem < rem {
			rem = totRem
		}
	}
	return max(rem, 0)
}

func (p PassInfo) ScopeText() string       { return ScopeLabel(p.Scope) }
func (p PassInfo) BenefitTypeText() string { return BenefitTypeLabel(p.BenefitType) }
func (p PassInfo) DiscountText() string    { return DiscountBPSLabel(p.DiscountBPS) }
func (p PassInfo) PriceText() string       { return platform.PriceText(p.PriceCents) }
func (p PassInfo) PayMethodText() string {
	switch strings.ToLower(strings.TrimSpace(p.PayMethod)) {
	case "cash":
		return "现金"
	case "card":
		return "刷卡"
	case "balance":
		return "储值"
	case "other":
		return "其他"
	default:
		return "扫码"
	}
}
func (p PassInfo) IsExhaustedFreeQuota() bool {
	return p.BenefitType == "free_quota" && p.TotalLimit > 0 && p.UsedTotal >= p.TotalLimit
}
func (p PassInfo) MaxUnitText() string {
	if p.MaxUnitCents <= 0 {
		return "不限"
	}
	return platform.PriceText(p.MaxUnitCents)
}
func (p PassInfo) CapModeText() string {
	if p.CapMode == "block" {
		return "超额不可用"
	}
	return "超额补差"
}
func (p PassInfo) StartsText() string  { return platform.DateTimeText(&p.StartsAt) }
func (p PassInfo) ExpiresText() string { return platform.DateTimeText(&p.ExpiresAt) }
func (p PassInfo) IsActiveAt(now time.Time) bool {
	return p.Status == "active" && !p.StartsAt.After(now) && p.ExpiresAt.After(now)
}
func (p PassInfo) IsPendingAt(now time.Time) bool {
	return p.Status == "active" && p.StartsAt.After(now) && p.ExpiresAt.After(now)
}
func (p PassInfo) IsExpired() bool {
	return p.Status == "active" && !p.ExpiresAt.After(time.Now())
}
func (p PassInfo) StatusLabel() string {
	if p.Status == "revoked" {
		return "已作废"
	}
	now := time.Now()
	if !p.ExpiresAt.After(now) {
		return "已过期"
	}
	if p.StartsAt.After(now) {
		return "待生效（续费排队）"
	}
	if p.IsExhaustedFreeQuota() {
		return "总次数已用完"
	}
	if p.HasFreeQuota() {
		if rem := p.RemainingToday(); rem > 0 {
			return fmt.Sprintf("生效中 · 今剩 %d 杯", rem)
		}
		return "今日次数已用完"
	}
	return "生效中"
}
func (p PassInfo) StatusBadgeClass() string {
	if p.Status == "revoked" || !p.ExpiresAt.After(time.Now()) || p.IsExhaustedFreeQuota() {
		return "bg-secondary"
	}
	if p.StartsAt.After(time.Now()) {
		return "bg-info text-dark"
	}
	if p.HasFreeQuota() && p.RemainingToday() > 0 {
		return "bg-success"
	}
	return "bg-primary"
}

// MemberSnapshot 汇聚结账与前端预览所需的会员实时快照。
type MemberSnapshot struct {
	ID                    int64
	MemberNo              string
	Name                  string
	Phone                 string
	TierID                *int64
	TierName              string
	TierDiscountBPS       int
	TierScope             string
	TierPointsRateBPS     int
	BalanceCents          int
	PrincipalBalanceCents int
	Points                int
	LifetimeSpentCents    int64
	LifetimeOrders        int
	Birthday              string
	Note                  string
	Active                bool
	ActivePass            *PassInfo
	ActivePasses          []PassInfo
}

func (m MemberSnapshot) BalanceText() string { return platform.PriceText(m.BalanceCents) }
func (m MemberSnapshot) TierDiscountText() string {
	if m.TierDiscountBPS <= 0 || m.TierDiscountBPS >= 10000 {
		return "无折扣"
	}
	return DiscountBPSLabel(m.TierDiscountBPS)
}

// DiscountRule 描述后台配置的一条预设折扣或畅饮方案。
type DiscountRule struct {
	ID              int64
	Name            string
	Kind            string // percent | fixed | round_down | comp | free_flow
	DiscountBPS     int
	FixedCents      int
	RoundUnitCents  int
	Scope           string // all | beer | retail
	MinAmountCents  int
	AllowedTaps     string
	MaxUnitCents    int
	AllowStaff      bool
	StackWithMember bool
	OncePerOrder    bool
	Active          bool
	SortOrder       int
}

func (r DiscountRule) KindText() string  { return DiscountKindLabel(r.Kind) }
func (r DiscountRule) ScopeText() string { return ScopeLabel(r.Scope) }
func (r DiscountRule) IsFreeFlow() bool  { return r.Kind == "free_flow" }
func (r DiscountRule) FreeFlowRestrictionText() string {
	var parts []string
	if taps := strings.TrimSpace(r.AllowedTaps); taps != "" {
		parts = append(parts, "酒头 "+strings.ReplaceAll(taps, ",", "/"))
	}
	if r.MaxUnitCents > 0 {
		parts = append(parts, "单杯≤"+platform.PriceText(r.MaxUnitCents))
	}
	if len(parts) == 0 {
		return "全酒头桶装不限价"
	}
	return strings.Join(parts, " · ")
}
func (r DiscountRule) Summary() string {
	switch r.Kind {
	case "percent":
		return DiscountBPSLabel(r.DiscountBPS)
	case "fixed":
		return "立减 " + platform.PriceText(r.FixedCents)
	case "round_down":
		return "抹零至 " + platform.PriceText(r.RoundUnitCents) + " 整倍"
	case "comp":
		return "全额免单"
	case "free_flow":
		return fmt.Sprintf("单人畅饮 %s（当日至次日07:00 · %s）", platform.PriceText(r.FixedCents), r.FreeFlowRestrictionText())
	default:
		return r.Name
	}
}

// FreeFlowSession 表示某张台位账单正在进行的单人畅饮会话（当日营业日至次日 07:00 有效）及已记账杯数进度。
type FreeFlowSession struct {
	ID             int64      `json:"id"`
	OrderID        int64      `json:"order_id"`
	DiscountRuleID *int64     `json:"discount_rule_id,omitempty"`
	RuleName       string     `json:"rule_name"`
	UnitPriceCents int        `json:"unit_price_cents"`
	Headcount      int        `json:"headcount"`
	TotalPaidCents int        `json:"total_paid_cents"`
	AllowedTaps    string     `json:"allowed_taps"`
	MaxUnitCents   int        `json:"max_unit_cents"`
	Status         string     `json:"status"` // active | ended
	StartedAt      time.Time  `json:"started_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
	Actor          string     `json:"actor"`
	Note           string     `json:"note"`
	RecordedCups   int        `json:"recorded_cups"`
	RecordedML     int        `json:"recorded_ml"`
}

func (f FreeFlowSession) IsActiveAt(now time.Time) bool {
	return f.ID > 0 && f.Status == "active" && (f.ExpiresAt.IsZero() || now.Before(f.ExpiresAt))
}

func (f FreeFlowSession) IsExpiredAt(now time.Time) bool {
	return f.ID > 0 && f.Status == "active" && !f.ExpiresAt.IsZero() && !now.Before(f.ExpiresAt)
}

func (f FreeFlowSession) IsActive() bool {
	return f.IsActiveAt(time.Now())
}

func (f FreeFlowSession) IsExpired() bool {
	return f.IsExpiredAt(time.Now())
}

// CoversBeerAt 判断指定时刻下指定酒头号与单杯原价是否在本次畅饮会话免费记账范围内。
func (f FreeFlowSession) CoversBeerAt(tapNo string, unitCents int, now time.Time) bool {
	if !f.IsActiveAt(now) {
		return false
	}
	if !MatchesAllowedTaps(f.AllowedTaps, tapNo) {
		return false
	}
	if f.MaxUnitCents > 0 && unitCents > f.MaxUnitCents {
		return false
	}
	return true
}

// CoversBeer 判断指定酒头号与单杯原价是否在本次畅饮会话当前免费记账范围内。
func (f FreeFlowSession) CoversBeer(tapNo string, unitCents int) bool {
	return f.CoversBeerAt(tapNo, unitCents, time.Now())
}

func (f FreeFlowSession) RestrictionText() string {
	return DiscountRule{
		Kind:         "free_flow",
		AllowedTaps:  f.AllowedTaps,
		MaxUnitCents: f.MaxUnitCents,
	}.FreeFlowRestrictionText()
}

func (f FreeFlowSession) UnitPriceText() string { return platform.PriceText(f.UnitPriceCents) }
func (f FreeFlowSession) TotalPaidText() string { return platform.PriceText(f.TotalPaidCents) }
func (f FreeFlowSession) StartedText() string   { return platform.DateTimeText(&f.StartedAt) }
func (f FreeFlowSession) ExpiresText() string   { return platform.DateTimeText(&f.ExpiresAt) }
func (f FreeFlowSession) EndedText() string     { return platform.DateTimeText(f.EndedAt) }

// CustomDiscount 表示店长/BOSS 在点餐台临时录入的自定义打折或立减。
type CustomDiscount struct {
	Kind        string // percent | fixed
	DiscountBPS int
	FixedCents  int
	Scope       string // all | beer | retail
	Note        string
}

func (c CustomDiscount) Summary() string {
	switch c.Kind {
	case "fixed":
		return "自定义立减 " + platform.PriceText(c.FixedCents)
	default:
		return "自定义" + DiscountBPSLabel(c.DiscountBPS)
	}
}

type OrderLineInput struct {
	ItemID    int64
	Kind      string // beer | retail
	Name      string
	TapNo     string
	UnitCents int
	Qty       int
	ML        int
}

type LinePricing struct {
	ItemID            int64  `json:"item_id"`
	Kind              string `json:"kind"`
	GrossCents        int    `json:"gross_cents"`
	DiscountCents     int    `json:"discount_cents"`
	PaidCents         int    `json:"paid_cents"`
	FreeFlowDiscCents int    `json:"free_flow_disc_cents"`
	FreeFlowCovered   bool   `json:"free_flow_covered"`
	PassRedeemedQty   int    `json:"pass_redeemed_qty"`
	PassDiscCents     int    `json:"pass_disc_cents"`
	TierDiscCents     int    `json:"tier_disc_cents"`
	ManualDiscCents   int    `json:"manual_disc_cents"`
	PointsDiscCents   int    `json:"points_disc_cents"`
}

type PricingRequest struct {
	Lines             []OrderLineInput
	Member            *MemberSnapshot
	ActiveFreeFlow    *FreeFlowSession
	Now               time.Time
	UsePass           bool
	PassCupsRequested int // <=0 表示按今日可用配额自动核销符合条件最高价杯
	Rule              *DiscountRule
	UsedRuleIDs       map[int64]bool
	Custom            *CustomDiscount
	DiscountNote      string
	UsePoints         bool
	UseBalance        bool
	PayMethod         string
	ActorRole         string
	LoyaltyCfg        settings.LoyaltyConfig
}

type PricingResult struct {
	GrossCents            int           `json:"gross_cents"`
	AmountCents           int           `json:"amount_cents"`
	DiscountCents         int           `json:"discount_cents"`
	FreeFlowDiscountCents int           `json:"free_flow_discount_cents"`
	FreeFlowCups          int           `json:"free_flow_cups"`
	FreeFlowID            *int64        `json:"free_flow_id,omitempty"`
	PassDiscountCents     int           `json:"pass_discount_cents"`
	PassQuotaSavedCents   int           `json:"pass_quota_saved_cents"`
	MemberDiscountCents   int           `json:"member_discount_cents"`
	ManualDiscountCents   int           `json:"manual_discount_cents"`
	PointsDiscountCents   int           `json:"points_discount_cents"`
	PassCupsUsed          int           `json:"pass_cups_used"`
	MemberPassID          *int64        `json:"member_pass_id,omitempty"`
	DiscountRuleID        *int64        `json:"discount_rule_id,omitempty"`
	DiscountLabel         string        `json:"discount_label"`
	DiscountNote          string        `json:"discount_note"`
	PointsSpent           int           `json:"points_spent"`
	PointsEarned          int           `json:"points_earned"`
	BalancePaidCents      int           `json:"balance_paid_cents"`
	ExternalPaidCents     int           `json:"external_paid_cents"`
	LifetimeSpentDelta    int64         `json:"lifetime_spent_delta"`
	Lines                 []LinePricing `json:"lines"`
}

// allocateProRata 使用最大余数法把整单优惠分摊到符合条件且仍有余款的明细行，严格保证分摊和零尾差。
func allocateProRata(rems []int, indices []int, discount int) []int {
	alloc := make([]int, len(rems))
	if discount <= 0 || len(indices) == 0 {
		return alloc
	}
	var totalRem int64
	for _, idx := range indices {
		if rems[idx] > 0 {
			totalRem += int64(rems[idx])
		}
	}
	if totalRem <= 0 {
		return alloc
	}
	if int64(discount) >= totalRem {
		for _, idx := range indices {
			if rems[idx] > 0 {
				alloc[idx] = rems[idx]
			}
		}
		return alloc
	}

	type remPart struct {
		idx int
		rem int64
	}
	parts := make([]remPart, 0, len(indices))
	assigned := 0
	for _, idx := range indices {
		if rems[idx] <= 0 {
			continue
		}
		num := int64(discount) * int64(rems[idx])
		base := int(num / totalRem)
		if base > rems[idx] {
			base = rems[idx]
		}
		alloc[idx] = base
		assigned += base
		parts = append(parts, remPart{idx: idx, rem: num % totalRem})
	}
	leftover := discount - assigned
	if leftover > 0 {
		sort.SliceStable(parts, func(i, j int) bool {
			if parts[i].rem != parts[j].rem {
				return parts[i].rem > parts[j].rem
			}
			return parts[i].idx < parts[j].idx
		})
		for _, p := range parts {
			if leftover == 0 {
				break
			}
			if alloc[p.idx] < rems[p.idx] {
				alloc[p.idx]++
				leftover--
			}
		}
	}
	return alloc
}

// CalculateCheckout 是 POS 预览与结账事务共用的确定性纯算价管线。
// 顺序：权限校验 -> 月卡免单核销(免单规则跳过月卡) -> 会员折/包月折/手动折(抹零可叠加) -> 积分抵现 -> 最大余数逐行分摊 -> 余额/补差拆分 -> 攒积分。
func CalculateCheckout(req PricingRequest) (PricingResult, error) {
	if len(req.Lines) == 0 {
		return PricingResult{}, platform.UserErr("先勾选要结账的商品")
	}
	if req.Rule != nil && req.Custom != nil {
		return PricingResult{}, platform.UserErr("不能同时选择预设折扣和自定义折扣")
	}

	privileged := CanCustomDiscount(req.ActorRole)
	if req.Rule != nil {
		if !req.Rule.Active {
			return PricingResult{}, platform.UserErr("该折扣方案已停用")
		}
		if req.Rule.Kind == "free_flow" {
			return PricingResult{}, platform.UserErr("畅饮活动需先收费开通，再对活动内酒品记账")
		}
		if req.Rule.OncePerOrder && req.Rule.ID > 0 && req.UsedRuleIDs[req.Rule.ID] {
			return PricingResult{}, platform.UserErr("优惠方案「" + req.Rule.Name + "」每单仅限使用一次，本单已使用过")
		}
		if !req.Rule.AllowStaff && !privileged {
			return PricingResult{}, platform.UserErr("当前账号无权使用「" + req.Rule.Name + "」，请联系店长或 BOSS")
		}
		switch req.Rule.Kind {
		case "percent":
			if req.Rule.DiscountBPS < 100 || req.Rule.DiscountBPS > 10000 {
				return PricingResult{}, platform.UserErr("折扣规则折率配置异常")
			}
		case "fixed":
			if req.Rule.FixedCents < 0 {
				return PricingResult{}, platform.UserErr("折扣规则立减金额配置异常")
			}
		case "round_down":
			if req.Rule.RoundUnitCents < 0 {
				return PricingResult{}, platform.UserErr("折扣规则抹零单位配置异常")
			}
		case "comp":
		default:
			return PricingResult{}, platform.UserErr("不支持的折扣规则类型")
		}
	}
	if req.Custom != nil {
		if !privileged {
			return PricingResult{}, platform.UserErr("只有店长或 BOSS 可使用自定义打折或立减")
		}
		switch req.Custom.Kind {
		case "percent":
			if req.Custom.DiscountBPS < 100 || req.Custom.DiscountBPS > 10000 {
				return PricingResult{}, platform.UserErr("自定义折率需在 0.1 折到 10 折之间")
			}
		case "fixed":
			if req.Custom.FixedCents < 0 {
				return PricingResult{}, platform.UserErr("自定义立减金额不能为负")
			}
		default:
			return PricingResult{}, platform.UserErr("不支持的自定义折扣类型")
		}
	}
	if req.Member != nil {
		if !req.Member.Active {
			return PricingResult{}, platform.UserErr("该会员已停用")
		}
		if req.Member.BalanceCents < 0 || req.Member.Points < 0 {
			return PricingResult{}, platform.UserErr("会员余额或积分状态异常")
		}
	}

	cfg := req.LoyaltyCfg.Normalized()
	rems := make([]int, len(req.Lines))
	lineOut := make([]LinePricing, len(req.Lines))
	var grossTotal64 int64
	for i, l := range req.Lines {
		if l.UnitCents < 0 || l.Qty <= 0 {
			return PricingResult{}, platform.UserErr("账单商品单价或数量异常")
		}
		g64 := int64(l.UnitCents) * int64(l.Qty)
		if g64 > math.MaxInt32 || grossTotal64+g64 > math.MaxInt32 {
			return PricingResult{}, platform.UserErr("单笔结算金额超出系统上限")
		}
		g := int(g64)
		rems[i] = g
		grossTotal64 += g64
		lineOut[i] = LinePricing{
			ItemID:     l.ItemID,
			Kind:       l.Kind,
			GrossCents: g,
		}
	}
	grossTotal := int(grossTotal64)

	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	var res PricingResult
	res.GrossCents = grossTotal
	res.DiscountNote = strings.TrimSpace(req.DiscountNote)
	if req.Custom != nil && res.DiscountNote == "" {
		res.DiscountNote = strings.TrimSpace(req.Custom.Note)
	}
	if len([]rune(res.DiscountNote)) > 200 {
		return PricingResult{}, platform.UserErr("优惠备注过长（最多 200 字）")
	}

	var labels []string
	isComp := req.Rule != nil && req.Rule.Kind == "comp"

	// 0. 畅饮会话覆盖（活动酒头号与价格上限内的桶装啤酒记账为 ¥0，不浪费月卡当日配额；过次日 07:00 自动失效）
	if req.ActiveFreeFlow != nil && req.ActiveFreeFlow.IsActiveAt(now) {
		for i, l := range req.Lines {
			if l.Kind != "beer" || !req.ActiveFreeFlow.CoversBeerAt(l.TapNo, l.UnitCents, now) {
				continue
			}
			saved := rems[i]
			rems[i] = 0
			lineOut[i].FreeFlowCovered = true
			lineOut[i].FreeFlowDiscCents = saved
			res.FreeFlowDiscountCents += saved
			res.FreeFlowCups += l.Qty
		}
		if res.FreeFlowCups > 0 {
			ffID := req.ActiveFreeFlow.ID
			res.FreeFlowID = &ffID
			ffLbl := req.ActiveFreeFlow.RuleName
			if strings.Contains(ffLbl, "畅饮") {
				labels = append(labels, fmt.Sprintf("%s记账%d杯", ffLbl, res.FreeFlowCups))
			} else {
				labels = append(labels, fmt.Sprintf("%s畅饮记账%d杯", ffLbl, res.FreeFlowCups))
			}
		}
	}

	// 1. 月卡配额免单（仅跳过会被免单规则 comp 覆盖范围的商品，避免浪费配额；已被畅饮覆盖的杯型不消耗月卡）
	if req.UsePass && req.Member != nil && req.Member.ActivePass != nil && req.Member.ActivePass.IsActiveAt(now) {
		pass := req.Member.ActivePass
		avail := pass.RemainingToday()
		if req.PassCupsRequested > 0 && req.PassCupsRequested < avail {
			avail = req.PassCupsRequested
		}
		if avail > 0 {
			type cupSlot struct {
				lineIdx   int
				unitCents int
			}
			var slots []cupSlot
			for i, l := range req.Lines {
				if isComp && scopeMatches(req.Rule.Scope, l.Kind) {
					continue
				}
				if rems[i] <= 0 || l.UnitCents <= 0 || !scopeMatches(pass.Scope, l.Kind) {
					continue
				}
				if pass.MaxML > 0 && l.Kind == "beer" && l.ML > pass.MaxML {
					continue
				}
				if pass.CapMode == "block" && pass.MaxUnitCents > 0 && l.UnitCents > pass.MaxUnitCents {
					continue
				}
				for q := 0; q < min(l.Qty, avail); q++ {
					slots = append(slots, cupSlot{lineIdx: i, unitCents: l.UnitCents})
				}
			}
			sort.SliceStable(slots, func(i, j int) bool {
				if slots[i].unitCents != slots[j].unitCents {
					return slots[i].unitCents > slots[j].unitCents
				}
				return slots[i].lineIdx < slots[j].lineIdx
			})
			if len(slots) > avail {
				slots = slots[:avail]
			}
			for _, s := range slots {
				saved := s.unitCents
				if pass.MaxUnitCents > 0 && saved > pass.MaxUnitCents {
					saved = pass.MaxUnitCents
				}
				if saved > rems[s.lineIdx] {
					saved = rems[s.lineIdx]
				}
				if saved <= 0 {
					continue
				}
				rems[s.lineIdx] -= saved
				lineOut[s.lineIdx].PassRedeemedQty++
				lineOut[s.lineIdx].PassDiscCents += saved
				res.PassCupsUsed++
				res.PassQuotaSavedCents += saved
				res.PassDiscountCents += saved
			}
			if res.PassCupsUsed > 0 {
				pid := pass.ID
				res.MemberPassID = &pid
				labels = append(labels, fmt.Sprintf("%s免%d杯", pass.PlanName, res.PassCupsUsed))
			}
		}
	}

	// 工具函数：按范围筛选尚有余款的行索引并计算余款和（excludeScope 非空时排除已被其他规则覆盖的品类）
	eligibleIndicesWhere := func(scope, excludeScope string) ([]int, int) {
		var idxs []int
		sum := 0
		for i, l := range req.Lines {
			if rems[i] <= 0 || !scopeMatches(scope, l.Kind) {
				continue
			}
			if excludeScope != "" && scopeMatches(excludeScope, l.Kind) {
				continue
			}
			idxs = append(idxs, i)
			sum += rems[i]
		}
		return idxs, sum
	}
	eligibleIndices := func(scope string) ([]int, int) {
		return eligibleIndicesWhere(scope, "")
	}

	normScope := func(s string) string {
		s = strings.TrimSpace(s)
		if s == "" {
			return "all"
		}
		return s
	}

	applyAutoDiscount := func(excludeScope string) {
		if excludeScope == "all" {
			return
		}
		var tierDisc, passPctDisc int
		var tierIdxs, passIdxs []int
		if req.Member != nil && req.Member.TierDiscountBPS > 0 && req.Member.TierDiscountBPS < 10000 {
			var sum int
			tierIdxs, sum = eligibleIndicesWhere(req.Member.TierScope, excludeScope)
			tierDisc = int((int64(sum)*int64(10000-req.Member.TierDiscountBPS) + 5000) / 10000)
		}
		if req.UsePass && req.Member != nil && req.Member.ActivePass != nil &&
			req.Member.ActivePass.IsActiveAt(now) && req.Member.ActivePass.HasDiscount() {
			var sum int
			passIdxs, sum = eligibleIndicesWhere(req.Member.ActivePass.Scope, excludeScope)
			passPctDisc = int((int64(sum)*int64(10000-req.Member.ActivePass.DiscountBPS) + 5000) / 10000)
		}
		if passPctDisc > tierDisc && passPctDisc > 0 {
			alloc := allocateProRata(rems, passIdxs, passPctDisc)
			for i, d := range alloc {
				rems[i] -= d
				lineOut[i].PassDiscCents += d
			}
			res.PassDiscountCents += passPctDisc
			if res.MemberPassID == nil {
				pid := req.Member.ActivePass.ID
				res.MemberPassID = &pid
			}
			labels = append(labels, fmt.Sprintf("%s(%s)", req.Member.ActivePass.PlanName, DiscountBPSLabel(req.Member.ActivePass.DiscountBPS)))
			return
		}
		if tierDisc > 0 {
			alloc := allocateProRata(rems, tierIdxs, tierDisc)
			for i, d := range alloc {
				rems[i] -= d
				lineOut[i].TierDiscCents += d
			}
			res.MemberDiscountCents += tierDisc
			tierName := strings.TrimSpace(req.Member.TierName)
			if tierName == "" {
				tierName = "会员"
			}
			labels = append(labels, fmt.Sprintf("%s(%s)", tierName, DiscountBPSLabel(req.Member.TierDiscountBPS)))
		}
	}

	applyRuleDiscount := func(rule *DiscountRule) error {
		idxs, sum := eligibleIndices(rule.Scope)
		if rule.MinAmountCents > 0 && sum < rule.MinAmountCents {
			return platform.UserErrf("未达到「%s」使用门槛（需满 %s）", rule.Name, platform.PriceText(rule.MinAmountCents))
		}
		var disc int
		switch rule.Kind {
		case "percent":
			disc = int((int64(sum)*int64(10000-rule.DiscountBPS) + 5000) / 10000)
		case "fixed":
			disc = min(rule.FixedCents, sum)
		case "round_down":
			// 抹零只把正数账单向下取整到正倍数，不能把不足抹零单位的金额直接抹成 0 元免单
			if rule.RoundUnitCents > 0 && sum > rule.RoundUnitCents {
				disc = sum % rule.RoundUnitCents
			}
		case "comp":
			disc = sum
		}
		rid := rule.ID
		if disc > 0 {
			res.DiscountRuleID = &rid
			alloc := allocateProRata(rems, idxs, disc)
			for i, d := range alloc {
				rems[i] -= d
				lineOut[i].ManualDiscCents += d
			}
			res.ManualDiscountCents += disc
			labels = append(labels, rule.Name)
		} else if rule.Kind == "comp" && len(idxs) > 0 {
			res.DiscountRuleID = &rid
			labels = append(labels, rule.Name)
		}
		return nil
	}

	// 2. 剩余金额折扣（默认同品类不折上折；round_down 开启 stack_with_member 时可叠在会员折后；
	//    局部范围规则仅屏蔽其覆盖品类的自动会员折，未覆盖品类仍保留会员/包月自动折）
	switch {
	case isComp:
		if err := applyRuleDiscount(req.Rule); err != nil {
			return PricingResult{}, err
		}
		if ruleScope := normScope(req.Rule.Scope); ruleScope != "all" {
			applyAutoDiscount(ruleScope)
		}
	case req.Rule != nil && req.Rule.Kind == "round_down" && req.Rule.StackWithMember:
		applyAutoDiscount("")
		if err := applyRuleDiscount(req.Rule); err != nil {
			return PricingResult{}, err
		}
	case req.Rule != nil:
		if err := applyRuleDiscount(req.Rule); err != nil {
			return PricingResult{}, err
		}
		if ruleScope := normScope(req.Rule.Scope); ruleScope != "all" {
			applyAutoDiscount(ruleScope)
		}
	case req.Custom != nil:
		scope := normScope(req.Custom.Scope)
		idxs, sum := eligibleIndices(scope)
		var disc int
		switch req.Custom.Kind {
		case "percent":
			disc = int((int64(sum)*int64(10000-req.Custom.DiscountBPS) + 5000) / 10000)
		case "fixed":
			disc = min(req.Custom.FixedCents, sum)
		}
		if disc > 0 {
			alloc := allocateProRata(rems, idxs, disc)
			for i, d := range alloc {
				rems[i] -= d
				lineOut[i].ManualDiscCents += d
			}
			res.ManualDiscountCents += disc
			labels = append(labels, req.Custom.Summary())
		}
		if scope != "all" {
			applyAutoDiscount(scope)
		}
	default:
		applyAutoDiscount("")
	}

	// 3. 积分抵现
	if req.UsePoints && req.Member != nil && req.Member.Points > 0 && cfg.PointsRedeemRate > 0 && cfg.PointsMaxPct > 0 {
		idxs, sum := eligibleIndices("all")
		if sum > 0 {
			maxByPct := int((int64(sum) * int64(cfg.PointsMaxPct)) / 100)
			var maxPtsByCap int
			if cfg.PointsRedeemRate >= 100 {
				// 1 分钱需 >=1 积分：向上取整才能换满 maxByPct，避免非整除汇率下少抵 1 分
				maxPtsByCap = int((int64(maxByPct)*int64(cfg.PointsRedeemRate) + 99) / 100)
			} else {
				// 1 积分价值 >1 分钱：向下取整避免末位积分被封顶截断导致多扣分
				maxPtsByCap = int((int64(maxByPct) * int64(cfg.PointsRedeemRate)) / 100)
			}
			pointsSpent := min(req.Member.Points, maxPtsByCap)
			ptsCents := int((int64(pointsSpent) * 100) / int64(cfg.PointsRedeemRate))
			if ptsCents > maxByPct {
				ptsCents = maxByPct
			}
			if ptsCents > 0 {
				exactPts := int((int64(ptsCents)*int64(cfg.PointsRedeemRate) + 99) / 100)
				if exactPts > 0 && exactPts < pointsSpent {
					pointsSpent = exactPts
				}
				alloc := allocateProRata(rems, idxs, ptsCents)
				for i, d := range alloc {
					rems[i] -= d
					lineOut[i].PointsDiscCents += d
				}
				res.PointsDiscountCents = ptsCents
				res.PointsSpent = pointsSpent
				labels = append(labels, fmt.Sprintf("积分抵%s", platform.PriceText(ptsCents)))
			}
		}
	}

	// 4. 汇总每行最终净实收与总让利
	for i := range lineOut {
		lineOut[i].PaidCents = rems[i]
		lineOut[i].DiscountCents = lineOut[i].GrossCents - rems[i]
		res.AmountCents += rems[i]
	}
	res.DiscountCents = res.GrossCents - res.AmountCents
	res.DiscountLabel = strings.Join(labels, " + ")
	res.Lines = lineOut

	// 5. 储值余额与外部补差拆分
	method := strings.ToLower(strings.TrimSpace(req.PayMethod))
	if method == "balance" || req.UseBalance {
		if req.Member == nil {
			return PricingResult{}, platform.UserErr("请先绑定会员再使用储值余额结账")
		}
		if res.AmountCents > 0 {
			if method == "balance" && req.Member.BalanceCents < res.AmountCents {
				return PricingResult{}, platform.UserErrf("会员储值余额不足（当前 %s，应付 %s），请改选扫码/现金/刷卡并勾选余额抵扣补差",
					platform.PriceText(req.Member.BalanceCents), platform.PriceText(res.AmountCents))
			}
			balPaid := min(res.AmountCents, req.Member.BalanceCents)
			res.BalancePaidCents = balPaid
			res.ExternalPaidCents = res.AmountCents - balPaid
		}
	} else {
		res.ExternalPaidCents = res.AmountCents
	}

	// 6. 实付消费攒积分与累计消费额
	if req.Member != nil && res.AmountCents > 0 {
		res.LifetimeSpentDelta = int64(res.AmountCents)
		res.PointsEarned = ComputeEarnedPoints(res.AmountCents, req.Member, cfg)
	}

	return res, nil
}

// ComputeEarnedPoints 按会员等级积分倍率和门店配置计算实付金额可得积分。
func ComputeEarnedPoints(amountCents int, member *MemberSnapshot, cfg settings.LoyaltyConfig) int {
	if member == nil || amountCents <= 0 || cfg.PointsPerYuan <= 0 {
		return 0
	}
	rateBPS := member.TierPointsRateBPS
	if member.TierID == nil && rateBPS == 0 {
		rateBPS = 10000
	}
	if rateBPS <= 0 {
		return 0
	}
	return int(int64(amountCents) * int64(cfg.PointsPerYuan) * int64(rateBPS) / 1000000)
}
