package loyalty

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

// ---------- 月卡方案模板与持卡实例 ----------

type PassPlan struct {
	ID           int64
	Name         string
	PriceCents   int
	DurationDays int
	Scope        string // beer | all
	BenefitType  string // free_quota | discount | hybrid
	DailyLimit   int
	TotalLimit   int
	MaxML        int
	MaxUnitCents int
	CapMode      string // pay_diff | block
	DiscountBPS  int
	Active       bool
	SortOrder    int
	Note         string
	CreatedAt    time.Time
}

func (p PassPlan) PriceText() string       { return platform.PriceText(p.PriceCents) }
func (p PassPlan) PriceInput() string      { return platform.MoneyInput(p.PriceCents) }
func (p PassPlan) ScopeText() string       { return ScopeLabel(p.Scope) }
func (p PassPlan) BenefitTypeText() string { return BenefitTypeLabel(p.BenefitType) }
func (p PassPlan) DiscountText() string    { return DiscountBPSLabel(p.DiscountBPS) }
func (p PassPlan) MaxUnitText() string {
	if p.MaxUnitCents <= 0 {
		return "不限"
	}
	return platform.PriceText(p.MaxUnitCents)
}
func (p PassPlan) RuleSummary() string {
	var parts []string
	parts = append(parts, fmt.Sprintf("%d天", p.DurationDays))
	parts = append(parts, ScopeLabel(p.Scope))
	if p.BenefitType == "free_quota" || p.BenefitType == "hybrid" {
		if p.DailyLimit > 0 {
			parts = append(parts, fmt.Sprintf("每日%d杯", p.DailyLimit))
		}
		if p.TotalLimit > 0 {
			parts = append(parts, fmt.Sprintf("共%d杯", p.TotalLimit))
		}
		if p.MaxML > 0 {
			parts = append(parts, fmt.Sprintf("≤%dml", p.MaxML))
		}
		if p.MaxUnitCents > 0 {
			mode := "超额补差"
			if p.CapMode == "block" {
				mode = "超额不可用"
			}
			parts = append(parts, fmt.Sprintf("封顶%s(%s)", platform.PriceText(p.MaxUnitCents), mode))
		}
	}
	if p.BenefitType == "discount" || p.BenefitType == "hybrid" {
		parts = append(parts, DiscountBPSLabel(p.DiscountBPS))
	}
	return strings.Join(parts, " · ")
}

type PassUsage struct {
	ID              int64
	PassID          int64
	PlanName        string
	MemberID        int64
	MemberName      string
	MemberPhone     string
	OrderID         int64
	PaymentID       int64
	BusinessDay     string
	Cups            int
	SavedCents      int
	RecognizedCents int
	VoidedAt        *time.Time
	CreatedAt       time.Time
}

func (u PassUsage) SavedText() string      { return platform.PriceText(u.SavedCents) }
func (u PassUsage) RecognizedText() string { return platform.PriceText(u.RecognizedCents) }
func (u PassUsage) CreatedText() string    { return platform.DateTimeText(&u.CreatedAt) }

type MemberPassSummary struct {
	Pass        PassInfo
	MemberName  string
	MemberPhone string
}

type IssuePassResult struct {
	Pass        PassInfo
	MemberName  string
	MemberPhone string
	Renewed     bool
	Replayed    bool
}

// CalcPassRecognizedCents 计算本次月卡核销应确认的权责收入增量（精确累计零漂移公式）。
// 以累计确认额减历史已确认额的方式保证多次核销累加严格等于卡售价、绝不超额也无舍入尾差漂移。
func CalcPassRecognizedCents(priceCents, totalLimit, dailyLimit, durationDays, usedBefore, cups, recognizedBefore int) int {
	if priceCents <= 0 || cups <= 0 || recognizedBefore >= priceCents {
		return 0
	}
	if usedBefore < 0 {
		usedBefore = 0
	}
	if recognizedBefore < 0 {
		recognizedBefore = 0
	}
	denom := totalLimit
	if denom <= 0 {
		denom = dailyLimit * durationDays
		if denom <= 0 {
			denom = 1
		}
	}
	usedAfter := min(usedBefore+cups, denom)
	var cum int
	if usedAfter == denom {
		cum = priceCents
	} else {
		cum = int((int64(priceCents) * int64(usedAfter)) / int64(denom))
	}
	delta := cum - recognizedBefore
	if delta <= 0 {
		return 0
	}
	maxRem := priceCents - recognizedBefore
	if delta > maxRem {
		return maxRem
	}
	return delta
}

func ListPassPlans(ctx context.Context, q platform.Querier, onlyActive bool) ([]PassPlan, error) {
	sqlStr := `select id, name, price_cents, duration_days, scope, benefit_type, daily_limit, total_limit,
		max_ml, max_unit_cents, cap_mode, discount_bps, active, sort_order, note, created_at
		from pass_plans`
	if onlyActive {
		sqlStr += ` where active`
	}
	sqlStr += ` order by sort_order asc, id asc`
	rows, err := q.Query(ctx, sqlStr)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PassPlan
	for rows.Next() {
		var p PassPlan
		if err := rows.Scan(&p.ID, &p.Name, &p.PriceCents, &p.DurationDays, &p.Scope, &p.BenefitType,
			&p.DailyLimit, &p.TotalLimit, &p.MaxML, &p.MaxUnitCents, &p.CapMode, &p.DiscountBPS,
			&p.Active, &p.SortOrder, &p.Note, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func GetPassPlan(ctx context.Context, q platform.Querier, id int64) (PassPlan, error) {
	var p PassPlan
	err := q.QueryRow(ctx, `select id, name, price_cents, duration_days, scope, benefit_type, daily_limit, total_limit,
		max_ml, max_unit_cents, cap_mode, discount_bps, active, sort_order, note, created_at
		from pass_plans where id=$1`, id).
		Scan(&p.ID, &p.Name, &p.PriceCents, &p.DurationDays, &p.Scope, &p.BenefitType,
			&p.DailyLimit, &p.TotalLimit, &p.MaxML, &p.MaxUnitCents, &p.CapMode, &p.DiscountBPS,
			&p.Active, &p.SortOrder, &p.Note, &p.CreatedAt)
	return p, err
}

func SavePassPlan(ctx context.Context, pool *pgxpool.Pool, p PassPlan) (int64, error) {
	p.Name = strings.TrimSpace(p.Name)
	p.Note = strings.TrimSpace(p.Note)
	p.Scope = strings.TrimSpace(p.Scope)
	p.BenefitType = strings.TrimSpace(p.BenefitType)
	p.CapMode = strings.TrimSpace(p.CapMode)
	if p.Scope == "" {
		p.Scope = "beer"
	}
	if p.BenefitType == "" {
		p.BenefitType = "free_quota"
	}
	if p.CapMode == "" {
		p.CapMode = "pay_diff"
	}
	if p.DurationDays == 0 {
		p.DurationDays = 31
	}
	if p.Name == "" {
		return 0, platform.UserErr("月卡方案名称不能为空")
	}
	if utf8.RuneCountInString(p.Name) > 80 {
		return 0, platform.UserErr("月卡名称最多 80 字")
	}
	if utf8.RuneCountInString(p.Note) > maxLoyaltyNoteLen {
		return 0, platform.UserErr("备注最多 300 字")
	}
	if p.PriceCents < 0 || p.PriceCents > maxMoneyCents {
		return 0, platform.UserErr("月卡售价需在 0 到 ¥100,000 之间")
	}
	if p.DurationDays < 1 || p.DurationDays > 3650 {
		return 0, platform.UserErr("有效天数需在 1 到 3650 天之间")
	}
	if p.Scope != "beer" && p.Scope != "all" {
		return 0, platform.UserErr("月卡适用范围无效")
	}
	if p.BenefitType != "free_quota" && p.BenefitType != "discount" && p.BenefitType != "hybrid" {
		return 0, platform.UserErr("月卡权益类型无效")
	}
	if p.CapMode != "pay_diff" && p.CapMode != "block" {
		return 0, platform.UserErr("超额处理方式无效")
	}

	// 按权益类型规范化并清零无关字段，防止前端残留字段污染快照
	switch p.BenefitType {
	case "free_quota":
		if p.DailyLimit < 0 || p.DailyLimit > 99 || p.TotalLimit < 0 || p.TotalLimit > 9999 {
			return 0, platform.UserErr("月卡次数限制超出范围")
		}
		if p.DailyLimit == 0 && p.TotalLimit == 0 {
			return 0, platform.UserErr("配额免单型月卡至少需设置每日次数或总次数上限")
		}
		if p.MaxML < 0 || p.MaxUnitCents < 0 || p.MaxUnitCents > maxMoneyCents {
			return 0, platform.UserErr("杯型和单杯封顶金额超出合理范围")
		}
		p.DiscountBPS = 10000
	case "discount":
		p.DailyLimit = 0
		p.TotalLimit = 0
		p.MaxML = 0
		p.MaxUnitCents = 0
		p.CapMode = "pay_diff"
		if p.DiscountBPS < 100 || p.DiscountBPS > 9999 {
			return 0, platform.UserErr("包月折率需在 0.1 折到 9.99 折之间")
		}
	case "hybrid":
		if p.DailyLimit < 0 || p.DailyLimit > 99 || p.TotalLimit < 0 || p.TotalLimit > 9999 {
			return 0, platform.UserErr("月卡次数限制超出范围")
		}
		if p.DailyLimit == 0 && p.TotalLimit == 0 {
			return 0, platform.UserErr("混合型月卡至少需设置每日次数或总次数上限")
		}
		if p.MaxML < 0 || p.MaxUnitCents < 0 || p.MaxUnitCents > maxMoneyCents {
			return 0, platform.UserErr("杯型和单杯封顶金额超出合理范围")
		}
		if p.DiscountBPS < 100 || p.DiscountBPS > 9999 {
			return 0, platform.UserErr("包月折率需在 0.1 折到 9.99 折之间")
		}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var id int64
	verb := "新建月卡方案"
	if p.ID == 0 {
		err = tx.QueryRow(ctx, `insert into pass_plans
			(name, price_cents, duration_days, scope, benefit_type, daily_limit, total_limit,
			 max_ml, max_unit_cents, cap_mode, discount_bps, active, sort_order, note)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) returning id`,
			p.Name, p.PriceCents, p.DurationDays, p.Scope, p.BenefitType, p.DailyLimit, p.TotalLimit,
			p.MaxML, p.MaxUnitCents, p.CapMode, p.DiscountBPS, p.Active, p.SortOrder, p.Note).Scan(&id)
	} else {
		verb = "更新月卡方案"
		err = tx.QueryRow(ctx, `update pass_plans
			set name=$2, price_cents=$3, duration_days=$4, scope=$5, benefit_type=$6, daily_limit=$7,
			    total_limit=$8, max_ml=$9, max_unit_cents=$10, cap_mode=$11, discount_bps=$12,
			    active=$13, sort_order=$14, note=$15
			where id=$1 returning id`,
			p.ID, p.Name, p.PriceCents, p.DurationDays, p.Scope, p.BenefitType, p.DailyLimit,
			p.TotalLimit, p.MaxML, p.MaxUnitCents, p.CapMode, p.DiscountBPS,
			p.Active, p.SortOrder, p.Note).Scan(&id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, platform.UserErr("找不到这个月卡方案")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return 0, platform.UserErr("月卡方案名称已存在")
	}
	if err != nil {
		return 0, err
	}

	statusText := "启用"
	if !p.Active {
		statusText = "停用"
	}
	detail := fmt.Sprintf("%s · 售价 %s · %s · %s", verb, p.PriceText(), p.RuleSummary(), statusText)
	if err := platform.LogOperation(ctx, tx, platform.OpPassPlan, "月卡方案 · "+p.Name, detail); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return id, nil
}

func TogglePassPlan(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var name string
	var active bool
	err = tx.QueryRow(ctx, `update pass_plans set active = not active where id=$1 returning name, active`, id).
		Scan(&name, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个月卡方案")
	}
	if err != nil {
		return err
	}
	detail := "停用月卡方案"
	if active {
		detail = "启用月卡方案"
	}
	if err := platform.LogOperation(ctx, tx, platform.OpPassPlan, "月卡方案 · "+name, detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// pickBestActivePass 从会员多张同时在效月卡中择优返回首选卡：
// 1. 当前仍有可用权益（当日免杯余量 > 0 或含包月折扣）优先于今日配额已用尽的纯免杯卡；
// 2. 均有可用权益时，有当日免杯余量的卡优先（核销完后下一杯自动回落到折扣卡）；
// 3. 同优先级按到期时间最早、ID 最小优先消耗。
func pickBestActivePass(passes []PassInfo, now time.Time) *PassInfo {
	if len(passes) == 0 {
		return nil
	}
	sorted := make([]PassInfo, len(passes))
	copy(sorted, passes)
	sort.SliceStable(sorted, func(i, j int) bool {
		ui, uj := sorted[i].IsUsableAt(now), sorted[j].IsUsableAt(now)
		if ui != uj {
			return ui
		}
		qi, qj := sorted[i].RemainingToday() > 0, sorted[j].RemainingToday() > 0
		if qi != qj {
			return qi
		}
		if !sorted[i].ExpiresAt.Equal(sorted[j].ExpiresAt) {
			return sorted[i].ExpiresAt.Before(sorted[j].ExpiresAt)
		}
		return sorted[i].ID < sorted[j].ID
	})
	best := sorted[0]
	return &best
}

// loadActivePassesForMember 读取会员当前所有在效未耗尽月卡并择优返回主卡；
// lockForUpdate=true 时按 (starts_at ASC, id ASC) 确定性顺序加行锁，避免多卡遮蔽与并发死锁。
func loadActivePassesForMember(ctx context.Context, q platform.Querier, memberID int64, now time.Time, lockForUpdate bool) ([]PassInfo, *PassInfo, error) {
	bizDay := platform.BusinessDayKey(now)
	lockClause := ""
	if lockForUpdate {
		lockClause = " for update"
	}
	rows, err := q.Query(ctx, `
		select id, member_id, plan_id, plan_name, scope, benefit_type, daily_limit, total_limit,
		       max_ml, max_unit_cents, cap_mode, discount_bps, price_cents, duration_days, pay_method,
		       starts_at, expires_at, used_total, recognized_cents, refund_cents, refunded_at, refund_note,
		       status, actor, note, created_at
		from member_passes
		where member_id=$1 and status='active' and starts_at <= $2 and expires_at > $2
		  and not (benefit_type = 'free_quota' and total_limit > 0 and used_total >= total_limit)
		order by starts_at asc, id asc`+lockClause, memberID, now)
	if err != nil {
		return nil, nil, err
	}
	var passes []PassInfo
	var passIDs []int64
	for rows.Next() {
		var p PassInfo
		if err := rows.Scan(&p.ID, &p.MemberID, &p.PlanID, &p.PlanName, &p.Scope, &p.BenefitType, &p.DailyLimit, &p.TotalLimit,
			&p.MaxML, &p.MaxUnitCents, &p.CapMode, &p.DiscountBPS, &p.PriceCents, &p.DurationDays, &p.PayMethod,
			&p.StartsAt, &p.ExpiresAt, &p.UsedTotal, &p.RecognizedCents, &p.RefundCents, &p.RefundedAt, &p.RefundNote,
			&p.Status, &p.Actor, &p.Note, &p.CreatedAt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		passes = append(passes, p)
		passIDs = append(passIDs, p.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(passes) == 0 {
		return nil, nil, nil
	}

	usedMap := make(map[int64]int, len(passes))
	urows, err := q.Query(ctx, `
		select member_pass_id, coalesce(sum(cups), 0)::int
		from member_pass_usages
		where member_pass_id = any($1::bigint[]) and business_day = $2 and voided_at is null
		group by member_pass_id`, passIDs, bizDay)
	if err != nil {
		return nil, nil, err
	}
	for urows.Next() {
		var pid int64
		var used int
		if err := urows.Scan(&pid, &used); err != nil {
			urows.Close()
			return nil, nil, err
		}
		usedMap[pid] = used
	}
	urows.Close()
	if err := urows.Err(); err != nil {
		return nil, nil, err
	}

	for i := range passes {
		passes[i].UsedToday = usedMap[passes[i].ID]
	}
	return passes, pickBestActivePass(passes, now), nil
}

func loadActivePassForMember(ctx context.Context, q platform.Querier, memberID int64, now time.Time, lockForUpdate bool) (*PassInfo, error) {
	_, best, err := loadActivePassesForMember(ctx, q, memberID, now, lockForUpdate)
	return best, err
}

func loadPassByIDForMember(ctx context.Context, q platform.Querier, memberID, passID int64, now time.Time, lockForUpdate bool) (*PassInfo, error) {
	bizDay := platform.BusinessDayKey(now)
	lockClause := ""
	if lockForUpdate {
		lockClause = " for update"
	}
	var p PassInfo
	err := q.QueryRow(ctx, `
		select id, member_id, plan_id, plan_name, scope, benefit_type, daily_limit, total_limit,
		       max_ml, max_unit_cents, cap_mode, discount_bps, price_cents, duration_days, pay_method,
		       starts_at, expires_at, used_total, recognized_cents, refund_cents, refunded_at, refund_note,
		       status, actor, note, created_at
		from member_passes
		where id=$1 and member_id=$2`+lockClause, passID, memberID).
		Scan(&p.ID, &p.MemberID, &p.PlanID, &p.PlanName, &p.Scope, &p.BenefitType, &p.DailyLimit, &p.TotalLimit,
			&p.MaxML, &p.MaxUnitCents, &p.CapMode, &p.DiscountBPS, &p.PriceCents, &p.DurationDays, &p.PayMethod,
			&p.StartsAt, &p.ExpiresAt, &p.UsedTotal, &p.RecognizedCents, &p.RefundCents, &p.RefundedAt, &p.RefundNote,
			&p.Status, &p.Actor, &p.Note, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, platform.UserErr("找不到这张月卡或月卡不属于当前会员")
	}
	if err != nil {
		return nil, err
	}
	if !p.IsActiveAt(now) {
		return nil, platform.UserErr("该月卡已作废、已过期或尚未生效")
	}
	if err := q.QueryRow(ctx, `select coalesce(sum(cups), 0)::int
		from member_pass_usages where member_pass_id=$1 and business_day=$2 and voided_at is null`, p.ID, bizDay).
		Scan(&p.UsedToday); err != nil {
		return nil, err
	}
	return &p, nil
}

// IssuePassTx 在已有事务中为会员办理或续费月卡，供 IssuePass 与 POS 原子建档办卡复用。
func IssuePassTx(ctx context.Context, tx pgx.Tx, memberID, planID int64, payMethod, note, idemKey string) (IssuePassResult, error) {
	method, err := normalizeRechargePayMethod(payMethod)
	if err != nil {
		return IssuePassResult{}, err
	}
	note, err = validateLoyaltyNote(note)
	if err != nil {
		return IssuePassResult{}, err
	}
	idemKey = NormalizeIdempotencyKey(idemKey)

	var name, phone string
	var balance, principal int
	var active bool
	err = tx.QueryRow(ctx, `select name, phone, balance_cents, principal_balance_cents, active
		from members where id=$1 for update`, memberID).Scan(&name, &phone, &balance, &principal, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return IssuePassResult{}, platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return IssuePassResult{}, err
	}

	if idemKey != "" {
		var existing PassInfo
		err := tx.QueryRow(ctx, `select id, member_id, plan_id, plan_name, scope, benefit_type, daily_limit, total_limit,
			max_ml, max_unit_cents, cap_mode, discount_bps, price_cents, duration_days, pay_method,
			starts_at, expires_at, used_total, recognized_cents, refund_cents, refunded_at, refund_note,
			status, actor, note, created_at
			from member_passes where member_id=$1 and idempotency_key=$2`, memberID, idemKey).
			Scan(&existing.ID, &existing.MemberID, &existing.PlanID, &existing.PlanName, &existing.Scope, &existing.BenefitType,
				&existing.DailyLimit, &existing.TotalLimit, &existing.MaxML, &existing.MaxUnitCents, &existing.CapMode, &existing.DiscountBPS,
				&existing.PriceCents, &existing.DurationDays, &existing.PayMethod, &existing.StartsAt, &existing.ExpiresAt,
				&existing.UsedTotal, &existing.RecognizedCents, &existing.RefundCents, &existing.RefundedAt, &existing.RefundNote,
				&existing.Status, &existing.Actor, &existing.Note, &existing.CreatedAt)
		if err == nil {
			return IssuePassResult{Pass: existing, MemberName: name, MemberPhone: phone, Replayed: true}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return IssuePassResult{}, err
		}
	}
	if !active {
		return IssuePassResult{}, platform.UserErr("该会员已停用，无法办卡")
	}

	plan, err := GetPassPlan(ctx, tx, planID)
	if errors.Is(err, pgx.ErrNoRows) || !plan.Active {
		return IssuePassResult{}, platform.UserErr("月卡方案不存在或已停用")
	}
	if err != nil {
		return IssuePassResult{}, err
	}

	if method == "balance" && plan.PriceCents > 0 {
		if balance < plan.PriceCents {
			return IssuePassResult{}, platform.UserErrf("储值余额不足购买「%s」（余额 %s，卡价 %s）",
				plan.Name, platform.PriceText(balance), platform.PriceText(plan.PriceCents))
		}
		principalDeduct := roundPrincipalDelta(principal, balance, plan.PriceCents)
		var newBal, newPrincipal int
		uerr := tx.QueryRow(ctx, `update members
			set balance_cents = balance_cents - $2,
			    principal_balance_cents = greatest(0, least(balance_cents - $2, principal_balance_cents - $3)),
			    updated_at = now()
			where id = $1 and balance_cents >= $2
			returning balance_cents, principal_balance_cents`,
			memberID, plan.PriceCents, principalDeduct).Scan(&newBal, &newPrincipal)
		if errors.Is(uerr, pgx.ErrNoRows) {
			return IssuePassResult{}, platform.UserErrf("储值余额不足购买「%s」", plan.Name)
		}
		if uerr != nil {
			return IssuePassResult{}, uerr
		}
		principalDelta := newPrincipal - principal
		if _, err := tx.Exec(ctx, `insert into member_balance_txns
			(member_id, kind, delta_cents, principal_delta_cents, balance_after_cents, pay_method, actor, note)
			values ($1, 'pass_buy', $2, $3, $4, 'balance', $5, $6)`,
			memberID, -plan.PriceCents, principalDelta, newBal, platform.OperationActor(ctx), "购买 "+plan.Name); err != nil {
			return IssuePassResult{}, err
		}
	}

	now := time.Now()
	var prevExpires time.Time
	renewed := false
	// 已用尽总次数的纯配额卡不再顺延排队，重购同方案立即生效，避免顾客付完钱却要等旧卡到期才能用
	err = tx.QueryRow(ctx, `select expires_at from member_passes
		where member_id=$1 and plan_id=$2 and status='active' and expires_at > $3
		  and not (benefit_type = 'free_quota' and total_limit > 0 and used_total >= total_limit)
		order by expires_at desc limit 1 for update`, memberID, plan.ID, now).Scan(&prevExpires)
	var startsAt, expiresAt time.Time
	if err == nil {
		renewed = true
		prevUTC8 := prevExpires.In(platform.ReportZone)
		startsAt = prevUTC8
		expiresAt = prevUTC8.AddDate(0, 0, plan.DurationDays)
	} else if errors.Is(err, pgx.ErrNoRows) {
		startsAt = now
		expiresAt = platform.BusinessDayStart(now).AddDate(0, 0, plan.DurationDays)
		if !expiresAt.After(startsAt) {
			expiresAt = startsAt.In(platform.ReportZone).AddDate(0, 0, plan.DurationDays)
		}
	} else {
		return IssuePassResult{}, err
	}

	var idemPtr *string
	if idemKey != "" {
		idemPtr = &idemKey
	}
	actor := platform.OperationActor(ctx)
	var pass PassInfo
	err = tx.QueryRow(ctx, `insert into member_passes
		(member_id, plan_id, plan_name, scope, benefit_type, daily_limit, total_limit,
		 max_ml, max_unit_cents, cap_mode, discount_bps, price_cents, duration_days, pay_method,
		 starts_at, expires_at, status, actor, note, idempotency_key)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,'active',$17,$18,$19)
		returning id, member_id, plan_id, plan_name, scope, benefit_type, daily_limit, total_limit,
		          max_ml, max_unit_cents, cap_mode, discount_bps, price_cents, duration_days, pay_method,
		          starts_at, expires_at, used_total, recognized_cents, refund_cents, refunded_at, refund_note,
		          status, actor, note, created_at`,
		memberID, plan.ID, plan.Name, plan.Scope, plan.BenefitType, plan.DailyLimit, plan.TotalLimit,
		plan.MaxML, plan.MaxUnitCents, plan.CapMode, plan.DiscountBPS, plan.PriceCents, plan.DurationDays, method,
		startsAt, expiresAt, actor, note, idemPtr).
		Scan(&pass.ID, &pass.MemberID, &pass.PlanID, &pass.PlanName, &pass.Scope, &pass.BenefitType,
			&pass.DailyLimit, &pass.TotalLimit, &pass.MaxML, &pass.MaxUnitCents, &pass.CapMode, &pass.DiscountBPS,
			&pass.PriceCents, &pass.DurationDays, &pass.PayMethod, &pass.StartsAt, &pass.ExpiresAt,
			&pass.UsedTotal, &pass.RecognizedCents, &pass.RefundCents, &pass.RefundedAt, &pass.RefundNote,
			&pass.Status, &pass.Actor, &pass.Note, &pass.CreatedAt)
	if err != nil {
		return IssuePassResult{}, err
	}

	verb := "办卡"
	if renewed {
		verb = "续费"
	}
	detail := fmt.Sprintf("%s「%s」· 实收 %s (%s) · 有效期至 %s", verb, plan.Name, platform.PriceText(plan.PriceCents), pass.PayMethodText(), pass.ExpiresText())
	if err := platform.LogOperation(ctx, tx, platform.OpPassIssue, platform.MemberSubject(name, phone), detail); err != nil {
		return IssuePassResult{}, err
	}
	return IssuePassResult{
		Pass:        pass,
		MemberName:  name,
		MemberPhone: phone,
		Renewed:     renewed,
	}, nil
}

// IssuePass 为会员办理或续费月卡：
// - 支持扫码/现金/刷卡/其他，也支持直接从会员储值余额扣款（pay_method="balance"）；
// - 若会员已有同方案在效月卡，自动顺延 starts_at = 原 expires_at，确保天数不浪费；
// - 新开卡以酒吧营业日（07:00-次日07:00）为边界计算 expires_at，现场即买即用。
func IssuePass(ctx context.Context, pool *pgxpool.Pool, memberID, planID int64, payMethod, note, idemKey string) (IssuePassResult, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return IssuePassResult{}, err
	}
	defer tx.Rollback(ctx)
	res, err := IssuePassTx(ctx, tx, memberID, planID, payMethod, note, idemKey)
	if err != nil {
		return IssuePassResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return IssuePassResult{}, err
	}
	return res, nil
}

// RefundPassTx 在已有事务中作废并退还月卡（按 members -> member_passes(starts_at ASC, id ASC) 锁序）：
// - refundCents < 0：默认按未核销余值 max(price_cents - recognized_cents, 0) 退；
// - refundCents == 0：仅作废不退；
// - refundCents > 0：校验 <= max(price_cents - refund_cents, 0)；
// - 若为储值余额购卡且退款额 > 0，按原购卡流水本金占比（兜底全额本金）写 kind='refund' 流水并相对增量恢复会员余额与本金；
// - 同事务前移重排同 plan_id 的排队续期卡，避免退卡后出现生效断档。
func RefundPassTx(ctx context.Context, tx pgx.Tx, memberID, passID int64, refundCents int, note string) (int, error) {
	cleanNote, err := validateLoyaltyNote(note)
	if err != nil {
		return 0, err
	}

	targetMemberID := memberID
	if targetMemberID <= 0 {
		err = tx.QueryRow(ctx, `select member_id from member_passes where id=$1`, passID).Scan(&targetMemberID)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, platform.UserErr("找不到这张月卡")
		}
		if err != nil {
			return 0, err
		}
	}

	var name, phone string
	var curBal, curPrincipal int
	err = tx.QueryRow(ctx, `select name, phone, balance_cents, principal_balance_cents from members where id=$1 for update`, targetMemberID).
		Scan(&name, &phone, &curBal, &curPrincipal)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return 0, err
	}

	type passRow struct {
		id              int64
		planID          *int64
		planName        string
		priceCents      int
		durationDays    int
		payMethod       string
		startsAt        time.Time
		expiresAt       time.Time
		recognizedCents int
		refundCents     int
		status          string
		createdAt       time.Time
	}
	rows, err := tx.Query(ctx, `
		select id, plan_id, plan_name, price_cents, duration_days, pay_method,
		       starts_at, expires_at, recognized_cents, refund_cents, status, created_at
		from member_passes
		where member_id=$1
		order by starts_at asc, id asc
		for update`, targetMemberID)
	if err != nil {
		return 0, err
	}
	var all []passRow
	var target *passRow
	for rows.Next() {
		var r passRow
		if err := rows.Scan(&r.id, &r.planID, &r.planName, &r.priceCents, &r.durationDays, &r.payMethod,
			&r.startsAt, &r.expiresAt, &r.recognizedCents, &r.refundCents, &r.status, &r.createdAt); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for i := range all {
		if all[i].id == passID {
			target = &all[i]
			break
		}
	}
	if target == nil {
		return 0, platform.UserErr("找不到这张月卡")
	}
	if target.status == "revoked" {
		return 0, platform.UserErr("这张月卡已经作废")
	}

	maxRefund := max(target.priceCents-target.refundCents, 0)
	var actualRefund int
	switch {
	case refundCents < 0:
		actualRefund = min(max(target.priceCents-target.recognizedCents, 0), maxRefund)
	case refundCents == 0:
		actualRefund = 0
	default:
		if refundCents > maxRefund {
			return 0, platform.UserErrf("退款金额不能超过月卡可退上限（最多 %s）", platform.PriceText(maxRefund))
		}
		actualRefund = refundCents
	}

	actor := platform.OperationActor(ctx)
	refundedToBalance := false
	if actualRefund > 0 && target.payMethod == "balance" {
		if int64(curBal)+int64(actualRefund) > math.MaxInt32 {
			return 0, platform.UserErr("退回后储值余额超出系统上限")
		}
		principalRefund := actualRefund
		var origDelta, origPrincipalDelta int
		perr := tx.QueryRow(ctx, `
			select delta_cents, principal_delta_cents
			from member_balance_txns
			where member_id=$1 and kind='pass_buy' and delta_cents = $2
			order by abs(extract(epoch from (created_at - $3))) asc, id desc
			limit 1`, targetMemberID, -target.priceCents, target.createdAt).Scan(&origDelta, &origPrincipalDelta)
		if perr == nil && origDelta < 0 {
			origPaid := -origDelta
			origPrincipal := max(0, min(-origPrincipalDelta, origPaid))
			principalRefund = int((int64(origPrincipal)*int64(actualRefund) + int64(origPaid)/2) / int64(origPaid))
			principalRefund = max(0, min(principalRefund, actualRefund))
		} else if perr != nil && !errors.Is(perr, pgx.ErrNoRows) {
			return 0, perr
		}

		var newBal, newPrincipal int
		if err := tx.QueryRow(ctx, `update members
			set balance_cents = balance_cents + $2,
			    principal_balance_cents = least(balance_cents + $2, principal_balance_cents + $3),
			    updated_at = now()
			where id = $1
			returning balance_cents, principal_balance_cents`,
			targetMemberID, actualRefund, principalRefund).Scan(&newBal, &newPrincipal); err != nil {
			return 0, err
		}
		actualPrincipalDelta := newPrincipal - curPrincipal
		refundNote := "退卡返还 · " + target.planName
		if cleanNote != "" {
			refundNote += " · " + cleanNote
		}
		if _, err := tx.Exec(ctx, `insert into member_balance_txns
			(member_id, kind, delta_cents, principal_delta_cents, balance_after_cents, pay_method, actor, note)
			values ($1, 'refund', $2, $3, $4, 'balance', $5, $6)`,
			targetMemberID, actualRefund, actualPrincipalDelta, newBal, actor, refundNote); err != nil {
			return 0, err
		}
		refundedToBalance = true
	}

	// 同事务前移重排同 plan_id 的排队续期卡，消除作废当前卡/中间排队卡导致的权益断档
	now := time.Now()
	shifted := 0
	if target.planID != nil {
		cursor := target.startsAt
		if now.After(cursor) {
			cursor = now
		}
		// 若同方案仍有其他正在生效中的卡（例如作废的是历史已过期卡或更晚排队卡），起点不得早于其到期时间，避免重叠
		for i := range all {
			other := &all[i]
			if other.id == target.id || other.status != "active" || other.planID == nil || *other.planID != *target.planID {
				continue
			}
			if !other.startsAt.After(now) && other.expiresAt.After(cursor) {
				cursor = other.expiresAt
			}
		}
		for i := range all {
			q := &all[i]
			if q.id == target.id || q.status != "active" || q.planID == nil || *q.planID != *target.planID {
				continue
			}
			if q.startsAt.Before(target.startsAt) || !q.startsAt.After(now) {
				continue
			}
			dur := q.durationDays
			if dur <= 0 {
				dur = max(1, int(math.Round(q.expiresAt.Sub(q.startsAt).Hours()/24)))
			}
			newStart := cursor
			newEnd := platform.BusinessDayStart(newStart).AddDate(0, 0, dur)
			if !newEnd.After(newStart) {
				newEnd = newStart.In(platform.ReportZone).AddDate(0, 0, dur)
			}
			if newStart.Before(q.startsAt) {
				if _, err := tx.Exec(ctx, `update member_passes set starts_at=$2, expires_at=$3 where id=$1`,
					q.id, newStart, newEnd); err != nil {
					return 0, err
				}
				shifted++
				cursor = newEnd
			} else if q.expiresAt.After(cursor) {
				cursor = q.expiresAt
			}
		}
	}

	if _, err := tx.Exec(ctx, `update member_passes
		set status='revoked',
		    refund_cents=$2,
		    refunded_at=now(),
		    refund_note=$3,
		    note=case when $3<>'' then $3 else note end
		where id=$1`,
		target.id, actualRefund, cleanNote); err != nil {
		return 0, err
	}

	detail := fmt.Sprintf("作废「%s」#%d", target.planName, target.id)
	if actualRefund > 0 {
		if refundedToBalance {
			detail += fmt.Sprintf(" · 退回储值 %s", platform.PriceText(actualRefund))
		} else {
			detail += fmt.Sprintf(" · 登记退款 %s", platform.PriceText(actualRefund))
		}
	} else {
		detail += " · 仅作废不退款"
	}
	if shifted > 0 {
		detail += fmt.Sprintf(" · %d张排队续期卡已前移生效", shifted)
	}
	if cleanNote != "" {
		detail += " · " + cleanNote
	}
	if err := platform.LogOperation(ctx, tx, platform.OpPassRevoke, platform.MemberSubject(name, phone), detail); err != nil {
		return 0, err
	}
	return actualRefund, nil
}

// RefundPass 按月卡 ID 作废并按需退款（refundCents < 0 按未核销余值退，0 仅作废不退，>0 按指定额退）。
func RefundPass(ctx context.Context, pool *pgxpool.Pool, passID int64, refundCents int, note string) (int, error) {
	return RefundPassForMember(ctx, pool, 0, passID, refundCents, note)
}

// RefundPassForMember 校验月卡归属指定会员后作废并按需退款（memberID <= 0 时自动反查归属会员）。
func RefundPassForMember(ctx context.Context, pool *pgxpool.Pool, memberID, passID int64, refundCents int, note string) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	refunded, err := RefundPassTx(ctx, tx, memberID, passID, refundCents, note)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return refunded, nil
}

// RevokePass 兼容既有调用方，默认按未核销余值（refundCents=-1）作废并退款。
func RevokePass(ctx context.Context, pool *pgxpool.Pool, memberID, passID int64, note string) error {
	_, err := RefundPassForMember(ctx, pool, memberID, passID, -1, note)
	return err
}

func ListPassesOverview(ctx context.Context, pool *pgxpool.Pool, statusFilter string) ([]MemberPassSummary, error) {
	now := time.Now()
	bizDay := platform.BusinessDayKey(now)
	rows, err := pool.Query(ctx, `
		select mp.id, mp.member_id, mp.plan_id, mp.plan_name, mp.scope, mp.benefit_type, mp.daily_limit, mp.total_limit,
		       mp.max_ml, mp.max_unit_cents, mp.cap_mode, mp.discount_bps, mp.price_cents, mp.duration_days, mp.pay_method,
		       mp.starts_at, mp.expires_at, mp.used_total, mp.recognized_cents, mp.refund_cents, mp.refunded_at, mp.refund_note,
		       mp.status, mp.actor, mp.note, mp.created_at,
		       coalesce((select sum(u.cups)::int from member_pass_usages u where u.member_pass_id = mp.id and u.business_day = $2 and u.voided_at is null), 0),
		       m.name, m.phone
		from member_passes mp
		join members m on m.id = mp.member_id
		where ($1 = ''
		       or ($1 = 'active'
		           and mp.status = 'active'
		           and mp.starts_at <= $3
		           and mp.expires_at > $3
		           and not (mp.benefit_type = 'free_quota' and mp.total_limit > 0 and mp.used_total >= mp.total_limit))
		       or ($1 = 'expired'
		           and (mp.status = 'revoked'
		                or mp.expires_at <= $3
		                or (mp.benefit_type = 'free_quota' and mp.total_limit > 0 and mp.used_total >= mp.total_limit))))
		order by (mp.status = 'active' and mp.starts_at <= $3 and mp.expires_at > $3
		          and not (mp.benefit_type = 'free_quota' and mp.total_limit > 0 and mp.used_total >= mp.total_limit)) desc,
		         mp.expires_at asc, mp.id desc
		limit 200`, statusFilter, bizDay, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemberPassSummary
	for rows.Next() {
		var row MemberPassSummary
		if err := rows.Scan(&row.Pass.ID, &row.Pass.MemberID, &row.Pass.PlanID, &row.Pass.PlanName, &row.Pass.Scope, &row.Pass.BenefitType,
			&row.Pass.DailyLimit, &row.Pass.TotalLimit, &row.Pass.MaxML, &row.Pass.MaxUnitCents, &row.Pass.CapMode, &row.Pass.DiscountBPS,
			&row.Pass.PriceCents, &row.Pass.DurationDays, &row.Pass.PayMethod, &row.Pass.StartsAt, &row.Pass.ExpiresAt,
			&row.Pass.UsedTotal, &row.Pass.RecognizedCents, &row.Pass.RefundCents, &row.Pass.RefundedAt, &row.Pass.RefundNote,
			&row.Pass.Status, &row.Pass.Actor, &row.Pass.Note, &row.Pass.CreatedAt,
			&row.Pass.UsedToday, &row.MemberName, &row.MemberPhone); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func ListRecentPassUsages(ctx context.Context, pool *pgxpool.Pool, limit int) ([]PassUsage, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := pool.Query(ctx, `
		select u.id, u.member_pass_id, mp.plan_name, u.member_id, m.name, m.phone,
		       u.order_id, u.payment_id, u.business_day, u.cups, u.saved_cents, u.recognized_cents, u.voided_at, u.created_at
		from member_pass_usages u
		join member_passes mp on mp.id = u.member_pass_id
		join members m on m.id = u.member_id
		where u.voided_at is null
		order by u.id desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PassUsage
	for rows.Next() {
		var u PassUsage
		if err := rows.Scan(&u.ID, &u.PassID, &u.PlanName, &u.MemberID, &u.MemberName, &u.MemberPhone,
			&u.OrderID, &u.PaymentID, &u.BusinessDay, &u.Cups, &u.SavedCents, &u.RecognizedCents, &u.VoidedAt, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
