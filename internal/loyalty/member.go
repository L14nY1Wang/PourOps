package loyalty

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

// ---------- 会员档案与检索 ----------

type Member struct {
	ID                    int64
	MemberNo              string
	Name                  string
	Phone                 string
	TierID                *int64
	TierName              string
	TierDiscountBPS       int
	BalanceCents          int
	PrincipalBalanceCents int
	Points                int
	LifetimeSpentCents    int64
	LifetimeOrders        int
	Birthday              string
	Note                  string
	Active                bool
	CreatedAt             time.Time
	UpdatedAt             time.Time
	ActivePass            *PassInfo
}

func (m Member) BalanceText() string       { return platform.PriceText(m.BalanceCents) }
func (m Member) PrincipalText() string     { return platform.PriceText(m.PrincipalBalanceCents) }
func (m Member) LifetimeSpentText() string { return platform.MoneyText64(m.LifetimeSpentCents) }
func (m Member) CreatedText() string       { return platform.DateTimeText(&m.CreatedAt) }
func (m Member) TierIDVal() int64 {
	if m.TierID == nil {
		return 0
	}
	return *m.TierID
}
func (m Member) TierDiscountText() string {
	if m.TierDiscountBPS <= 0 || m.TierDiscountBPS >= 10000 {
		return "无折扣"
	}
	return DiscountBPSLabel(m.TierDiscountBPS)
}

type MemberDetail struct {
	Member      Member
	Passes      []PassInfo
	BalanceTxns []BalanceTxn
	PointTxns   []PointTxn
	PassUsages  []PassUsage
}

type MemberSummary struct {
	TotalCount        int
	ActiveCount       int
	ActivePassCount   int
	TotalBalanceCents int64
	TotalPoints       int64
}

func (s MemberSummary) TotalBalanceText() string { return platform.MoneyText64(s.TotalBalanceCents) }

// MemberSnapshotOptions 控制加载结账会员快照时的锁与月卡读取行为。
type MemberSnapshotOptions struct {
	PassID        int64
	LockForUpdate bool
	SkipPass      bool // true 时跳过读取与锁定 member_passes（如开通畅饮无需核销月卡）
}

// LoadCheckoutMemberSnapshotOpts 按配置读取会员档案与在效月卡；
// LockForUpdate=true 且 SkipPass=false 时严格按 members -> member_passes(starts_at ASC, id ASC) 顺序加行锁。
func LoadCheckoutMemberSnapshotOpts(ctx context.Context, q platform.Querier, memberID int64, now time.Time, opts MemberSnapshotOptions) (*MemberSnapshot, error) {
	if memberID <= 0 {
		return nil, nil
	}
	lockClause := ""
	if opts.LockForUpdate {
		lockClause = " for update of m"
	}
	var snap MemberSnapshot
	var tierName *string
	var tierDisc, tierPts *int
	var tierScope *string
	err := q.QueryRow(ctx, `
		select m.id, m.member_no, m.name, m.phone, m.tier_id,
		       t.name, t.discount_bps, t.apply_scope, t.points_rate_bps,
		       m.balance_cents, m.principal_balance_cents, m.points,
		       m.lifetime_spent_cents, m.lifetime_orders, m.birthday, m.note, m.active
		from members m
		left join member_tiers t on t.id = m.tier_id and t.active
		where m.id = $1`+lockClause, memberID).
		Scan(&snap.ID, &snap.MemberNo, &snap.Name, &snap.Phone, &snap.TierID,
			&tierName, &tierDisc, &tierScope, &tierPts,
			&snap.BalanceCents, &snap.PrincipalBalanceCents, &snap.Points,
			&snap.LifetimeSpentCents, &snap.LifetimeOrders, &snap.Birthday, &snap.Note, &snap.Active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return nil, err
	}
	if tierName != nil {
		snap.TierName = *tierName
	}
	if tierDisc != nil {
		snap.TierDiscountBPS = *tierDisc
	} else {
		snap.TierDiscountBPS = 10000
	}
	if tierScope != nil {
		snap.TierScope = *tierScope
	} else {
		snap.TierScope = "all"
	}
	if tierPts != nil {
		snap.TierPointsRateBPS = *tierPts
	} else {
		snap.TierPointsRateBPS = 10000
	}

	if opts.SkipPass {
		return &snap, nil
	}
	if opts.PassID > 0 {
		pass, err := loadPassByIDForMember(ctx, q, memberID, opts.PassID, now, opts.LockForUpdate)
		if err != nil {
			return nil, err
		}
		snap.ActivePass = pass
		if pass != nil {
			snap.ActivePasses = []PassInfo{*pass}
		}
	} else {
		passes, best, err := loadActivePassesForMember(ctx, q, memberID, now, opts.LockForUpdate)
		if err != nil {
			return nil, err
		}
		snap.ActivePasses = passes
		snap.ActivePass = best
	}
	return &snap, nil
}

// LoadCheckoutMemberSnapshot 读取结账或账单展示所需的会员档案与有效月卡（lockForUpdate=true 时严格按 members -> member_passes 顺序加行锁）。
func LoadCheckoutMemberSnapshot(ctx context.Context, q platform.Querier, memberID, passID int64, now time.Time, lockForUpdate bool) (*MemberSnapshot, error) {
	return LoadCheckoutMemberSnapshotOpts(ctx, q, memberID, now, MemberSnapshotOptions{
		PassID:        passID,
		LockForUpdate: lockForUpdate,
	})
}

func MemberSummaryStats(ctx context.Context, pool *pgxpool.Pool) (MemberSummary, error) {
	var s MemberSummary
	now := time.Now()
	err := pool.QueryRow(ctx, `
		select count(*)::int,
		       count(*) filter (where active)::int,
		       coalesce(sum(balance_cents), 0)::bigint,
		       coalesce(sum(points), 0)::bigint,
		       (select count(*)::int from member_passes
		        where status='active' and starts_at <= $1 and expires_at > $1
		          and not (benefit_type = 'free_quota' and total_limit > 0 and used_total >= total_limit))
		from members`, now).
		Scan(&s.TotalCount, &s.ActiveCount, &s.TotalBalanceCents, &s.TotalPoints, &s.ActivePassCount)
	return s, err
}

// bestActivePassLateralSQL 与 pickBestActivePass 保持完全一致的多卡择优排序：
// 1. 当前仍有可用权益（当日免杯余量 > 0 或含包月折扣）优先；
// 2. 当日有免杯余量优先于纯折扣卡；
// 3. 同级按 expires_at ASC, id ASC 优先消耗先到期月卡。
const bestActivePassLateralSQL = `
		left join lateral (
			select p.id, p.plan_name, p.scope, p.benefit_type, p.daily_limit, p.total_limit,
			       p.max_ml, p.max_unit_cents, p.cap_mode, p.discount_bps, p.price_cents, p.duration_days,
			       p.starts_at, p.expires_at, p.used_total, p.recognized_cents, p.status, p.used_today
			from (
				select mp.id, mp.plan_name, mp.scope, mp.benefit_type, mp.daily_limit, mp.total_limit,
				       mp.max_ml, mp.max_unit_cents, mp.cap_mode, mp.discount_bps, mp.price_cents, mp.duration_days,
				       mp.starts_at, mp.expires_at, mp.used_total, mp.recognized_cents, mp.status,
				       coalesce((select sum(u.cups)::int from member_pass_usages u where u.member_pass_id = mp.id and u.business_day = %s and u.voided_at is null), 0) as used_today
				from member_passes mp
				where mp.member_id = m.id and mp.status='active' and mp.starts_at <= %s and mp.expires_at > %s
				  and not (mp.benefit_type = 'free_quota' and mp.total_limit > 0 and mp.used_total >= mp.total_limit)
			) p
			order by
				(
					((p.benefit_type in ('free_quota', 'hybrid'))
					 and (p.daily_limit > 0 or p.total_limit > 0)
					 and (p.daily_limit = 0 or p.used_today < p.daily_limit)
					 and (p.total_limit = 0 or p.used_total < p.total_limit))
					or ((p.benefit_type in ('discount', 'hybrid')) and p.discount_bps > 0 and p.discount_bps < 10000)
				) desc,
				(
					(p.benefit_type in ('free_quota', 'hybrid'))
					and (p.daily_limit > 0 or p.total_limit > 0)
					and (p.daily_limit = 0 or p.used_today < p.daily_limit)
					and (p.total_limit = 0 or p.used_total < p.total_limit)
				) desc,
				p.expires_at asc,
				p.id asc
			limit 1
		) ap on true`

func ListMembers(ctx context.Context, pool *pgxpool.Pool, q string, tierID int64, passFilter string) ([]Member, error) {
	q = strings.TrimSpace(q)
	if utf8.RuneCountInString(q) > maxAdminSearchLen {
		rs := []rune(q)
		q = string(rs[:maxAdminSearchLen])
	}
	escapedQ := platform.EscapeLike(q)
	now := time.Now()
	bizDay := platform.BusinessDayKey(now)
	sqlStr := `
		select m.id, m.member_no, m.name, m.phone, m.tier_id,
		       case when t.id is not null and not t.active then t.name || '（已停用）' else coalesce(t.name, '默认等级') end,
		       case when t.active then t.discount_bps else 10000 end,
		       m.balance_cents, m.principal_balance_cents, m.points,
		       m.lifetime_spent_cents, m.lifetime_orders, m.birthday, m.note, m.active,
		       m.created_at, m.updated_at,
		       ap.id, ap.plan_name, ap.scope, ap.benefit_type, ap.daily_limit, ap.total_limit,
		       ap.max_ml, ap.max_unit_cents, ap.cap_mode, ap.discount_bps, ap.price_cents, ap.duration_days,
		       ap.starts_at, ap.expires_at, ap.used_total, ap.recognized_cents, ap.status, ap.used_today
		from members m
		left join member_tiers t on t.id = m.tier_id` + fmt.Sprintf(bestActivePassLateralSQL, "$4", "$3", "$3") + `
		where ($1 = '' or m.name ilike '%'||$1||'%' escape '\' or m.phone ilike '%'||$1||'%' escape '\' or m.member_no ilike '%'||$1||'%' escape '\')
		  and ($2 = 0 or m.tier_id = $2)
		  and ($5 = '' or ($5 = 'has_pass' and ap.id is not null) or ($5 = 'no_pass' and ap.id is null))
		order by m.active desc, m.id desc
		limit 200`

	rows, err := pool.Query(ctx, sqlStr, escapedQ, tierID, now, bizDay, passFilter)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		var passID *int64
		var planName, scope, benefitType, capMode, passStatus *string
		var dailyLimit, totalLimit, maxML, maxUnit, discBPS, priceCents, durationDays, usedTotal, recognizedCents, usedToday *int
		var startsAt, expiresAt *time.Time
		if err := rows.Scan(&m.ID, &m.MemberNo, &m.Name, &m.Phone, &m.TierID,
			&m.TierName, &m.TierDiscountBPS,
			&m.BalanceCents, &m.PrincipalBalanceCents, &m.Points,
			&m.LifetimeSpentCents, &m.LifetimeOrders, &m.Birthday, &m.Note, &m.Active,
			&m.CreatedAt, &m.UpdatedAt,
			&passID, &planName, &scope, &benefitType, &dailyLimit, &totalLimit,
			&maxML, &maxUnit, &capMode, &discBPS, &priceCents, &durationDays,
			&startsAt, &expiresAt, &usedTotal, &recognizedCents, &passStatus, &usedToday); err != nil {
			return nil, err
		}
		if passID != nil {
			m.ActivePass = &PassInfo{
				ID:              *passID,
				MemberID:        m.ID,
				PlanName:        *planName,
				Scope:           *scope,
				BenefitType:     *benefitType,
				DailyLimit:      *dailyLimit,
				TotalLimit:      *totalLimit,
				MaxML:           *maxML,
				MaxUnitCents:    *maxUnit,
				CapMode:         *capMode,
				DiscountBPS:     *discBPS,
				PriceCents:      *priceCents,
				DurationDays:    *durationDays,
				StartsAt:        *startsAt,
				ExpiresAt:       *expiresAt,
				UsedTotal:       *usedTotal,
				RecognizedCents: *recognizedCents,
				UsedToday:       *usedToday,
				Status:          *passStatus,
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func scanMemberSnapshotRows(rows pgx.Rows) ([]MemberSnapshot, error) {
	var out []MemberSnapshot
	for rows.Next() {
		var m MemberSnapshot
		var passID *int64
		var planName, scope, benefitType, capMode *string
		var dailyLimit, totalLimit, maxML, maxUnit, discBPS, priceCents, durationDays, usedTotal, recognizedCents, usedToday *int
		var startsAt, expiresAt *time.Time
		if err := rows.Scan(&m.ID, &m.MemberNo, &m.Name, &m.Phone, &m.TierID,
			&m.TierName, &m.TierDiscountBPS, &m.TierScope, &m.TierPointsRateBPS,
			&m.BalanceCents, &m.PrincipalBalanceCents, &m.Points, &m.LifetimeSpentCents, &m.LifetimeOrders, &m.Active,
			&passID, &planName, &scope, &benefitType, &dailyLimit, &totalLimit,
			&maxML, &maxUnit, &capMode, &discBPS, &priceCents, &durationDays,
			&startsAt, &expiresAt, &usedTotal, &recognizedCents, &usedToday); err != nil {
			return nil, err
		}
		if passID != nil {
			m.ActivePass = &PassInfo{
				ID:              *passID,
				MemberID:        m.ID,
				PlanName:        *planName,
				Scope:           *scope,
				BenefitType:     *benefitType,
				DailyLimit:      *dailyLimit,
				TotalLimit:      *totalLimit,
				MaxML:           *maxML,
				MaxUnitCents:    *maxUnit,
				CapMode:         *capMode,
				DiscountBPS:     *discBPS,
				PriceCents:      *priceCents,
				DurationDays:    *durationDays,
				StartsAt:        *startsAt,
				ExpiresAt:       *expiresAt,
				UsedTotal:       *usedTotal,
				RecognizedCents: *recognizedCents,
				UsedToday:       *usedToday,
				Status:          "active",
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchMembers 供管理端及店长/BOSS 检索会员，限制关键词长度 <= 64 且要求至少 4 位 ASCII 或 2 字中文。
func SearchMembers(ctx context.Context, pool *pgxpool.Pool, q string, limit int) ([]MemberSnapshot, error) {
	q = strings.TrimSpace(q)
	if len(q) > maxAdminSearchLen || !hasEnoughSearchQuery(q) {
		return nil, nil
	}
	escapedQ := platform.EscapeLike(q)
	if limit <= 0 || limit > 30 {
		limit = defaultSearchResults
	}
	now := time.Now()
	bizDay := platform.BusinessDayKey(now)
	sqlStr := `
		select m.id, m.member_no, m.name, m.phone, m.tier_id,
		       coalesce(t.name, '普通会员'), coalesce(t.discount_bps, 10000), coalesce(t.apply_scope, 'all'), coalesce(t.points_rate_bps, 10000),
		       m.balance_cents, m.principal_balance_cents, m.points, m.lifetime_spent_cents, m.lifetime_orders, m.active,
		       ap.id, ap.plan_name, ap.scope, ap.benefit_type, ap.daily_limit, ap.total_limit,
		       ap.max_ml, ap.max_unit_cents, ap.cap_mode, ap.discount_bps, ap.price_cents, ap.duration_days,
		       ap.starts_at, ap.expires_at, ap.used_total, ap.recognized_cents, ap.used_today
		from members m
		left join member_tiers t on t.id = m.tier_id and t.active` + fmt.Sprintf(bestActivePassLateralSQL, "$3", "$2", "$2") + `
		where m.active
		  and (m.phone ilike '%'||$5||'%' escape '\' or m.name ilike '%'||$5||'%' escape '\' or m.member_no ilike '%'||$5||'%' escape '\')
		order by (btrim(m.phone) = $1) desc, (m.phone like '%'||$5 escape '\') desc, m.lifetime_spent_cents desc, m.id desc
		limit $4`

	rows, err := pool.Query(ctx, sqlStr, q, now, bizDay, limit, escapedQ)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemberSnapshotRows(rows)
}

// SearchMembersForStaff 供普通店员在 POS 检索会员：
// 严格禁止任意子串 ILIKE（彻底消除 M000 遍历全库与 40 次请求逐位还原脱敏手机号的 Oracle 漏洞）：
// - 限制 len(query) <= 40；
// - 4 位纯 ASCII 数字仅匹配手机尾号 right(btrim(phone), 4) = $1；
// - 其余仅支持完整手机号精确匹配或完整会员卡号大小写不敏感精确匹配。
func SearchMembersForStaff(ctx context.Context, q platform.Querier, query string, limit int) ([]MemberSnapshot, error) {
	query = strings.TrimSpace(query)
	if query == "" || len(query) > maxStaffSearchLen {
		return nil, nil
	}
	if limit <= 0 || limit > 30 {
		limit = defaultSearchResults
	}
	now := time.Now()
	bizDay := platform.BusinessDayKey(now)

	selectHead := `
		select m.id, m.member_no, m.name, m.phone, m.tier_id,
		       coalesce(t.name, '普通会员'), coalesce(t.discount_bps, 10000), coalesce(t.apply_scope, 'all'), coalesce(t.points_rate_bps, 10000),
		       m.balance_cents, m.principal_balance_cents, m.points, m.lifetime_spent_cents, m.lifetime_orders, m.active,
		       ap.id, ap.plan_name, ap.scope, ap.benefit_type, ap.daily_limit, ap.total_limit,
		       ap.max_ml, ap.max_unit_cents, ap.cap_mode, ap.discount_bps, ap.price_cents, ap.duration_days,
		       ap.starts_at, ap.expires_at, ap.used_total, ap.recognized_cents, ap.used_today
		from members m
		left join member_tiers t on t.id = m.tier_id and t.active` + fmt.Sprintf(bestActivePassLateralSQL, "$3", "$2", "$2")

	var sqlStr string
	if len(query) == 4 && isAllASCIIDigits(query) {
		sqlStr = selectHead + `
		where m.active and right(btrim(m.phone), 4) = $1
		order by m.lifetime_spent_cents desc, m.id desc
		limit $4`
	} else {
		sqlStr = selectHead + `
		where m.active
		  and (btrim(m.phone) = $1 or (btrim(m.member_no) <> '' and lower(btrim(m.member_no)) = lower($1)))
		order by (btrim(m.phone) = $1) desc, m.lifetime_spent_cents desc, m.id desc
		limit $4`
	}

	rows, err := q.Query(ctx, sqlStr, query, now, bizDay, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemberSnapshotRows(rows)
}

func GetMemberDetail(ctx context.Context, pool *pgxpool.Pool, id int64) (MemberDetail, error) {
	var d MemberDetail
	now := time.Now()
	bizDay := platform.BusinessDayKey(now)
	err := pool.QueryRow(ctx, `
		select m.id, m.member_no, m.name, m.phone, m.tier_id,
		       case when t.id is not null and not t.active then t.name || '（已停用）' else coalesce(t.name, '默认等级') end,
		       case when t.active then t.discount_bps else 10000 end,
		       m.balance_cents, m.principal_balance_cents, m.points,
		       m.lifetime_spent_cents, m.lifetime_orders, m.birthday, m.note, m.active,
		       m.created_at, m.updated_at
		from members m
		left join member_tiers t on t.id = m.tier_id
		where m.id=$1`, id).
		Scan(&d.Member.ID, &d.Member.MemberNo, &d.Member.Name, &d.Member.Phone, &d.Member.TierID,
			&d.Member.TierName, &d.Member.TierDiscountBPS,
			&d.Member.BalanceCents, &d.Member.PrincipalBalanceCents, &d.Member.Points,
			&d.Member.LifetimeSpentCents, &d.Member.LifetimeOrders, &d.Member.Birthday, &d.Member.Note, &d.Member.Active,
			&d.Member.CreatedAt, &d.Member.UpdatedAt)
	if err != nil {
		return d, err
	}

	prows, err := pool.Query(ctx, `
		select mp.id, mp.member_id, mp.plan_id, mp.plan_name, mp.scope, mp.benefit_type, mp.daily_limit, mp.total_limit,
		       mp.max_ml, mp.max_unit_cents, mp.cap_mode, mp.discount_bps, mp.price_cents, mp.duration_days, mp.pay_method,
		       mp.starts_at, mp.expires_at, mp.used_total, mp.recognized_cents, mp.refund_cents, mp.refunded_at, mp.refund_note,
		       mp.status, mp.actor, mp.note, mp.created_at,
		       coalesce((select sum(u.cups)::int from member_pass_usages u where u.member_pass_id = mp.id and u.business_day = $2 and u.voided_at is null), 0)
		from member_passes mp
		where mp.member_id=$1
		order by (mp.status='active' and mp.expires_at > $3 and not (mp.benefit_type='free_quota' and mp.total_limit > 0 and mp.used_total >= mp.total_limit)) desc,
		         mp.expires_at asc, mp.id asc
		limit 50`, id, bizDay, now)
	if err != nil {
		return d, err
	}
	var activeCandidates []PassInfo
	for prows.Next() {
		var p PassInfo
		if err := prows.Scan(&p.ID, &p.MemberID, &p.PlanID, &p.PlanName, &p.Scope, &p.BenefitType,
			&p.DailyLimit, &p.TotalLimit, &p.MaxML, &p.MaxUnitCents, &p.CapMode, &p.DiscountBPS,
			&p.PriceCents, &p.DurationDays, &p.PayMethod, &p.StartsAt, &p.ExpiresAt,
			&p.UsedTotal, &p.RecognizedCents, &p.RefundCents, &p.RefundedAt, &p.RefundNote,
			&p.Status, &p.Actor, &p.Note, &p.CreatedAt, &p.UsedToday); err != nil {
			prows.Close()
			return d, err
		}
		if p.IsActiveAt(now) && !p.IsExhaustedFreeQuota() {
			activeCandidates = append(activeCandidates, p)
		}
		d.Passes = append(d.Passes, p)
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return d, err
	}
	d.Member.ActivePass = pickBestActivePass(activeCandidates, now)

	brows, err := pool.Query(ctx, `
		select id, member_id, kind, delta_cents, principal_delta_cents, balance_after_cents,
		       pay_method, payment_id, actor, note, created_at
		from member_balance_txns where member_id=$1 order by id desc limit 50`, id)
	if err != nil {
		return d, err
	}
	for brows.Next() {
		var t BalanceTxn
		if err := brows.Scan(&t.ID, &t.MemberID, &t.Kind, &t.DeltaCents, &t.PrincipalDeltaCents,
			&t.BalanceAfterCents, &t.PayMethod, &t.PaymentID, &t.Actor, &t.Note, &t.CreatedAt); err != nil {
			brows.Close()
			return d, err
		}
		d.BalanceTxns = append(d.BalanceTxns, t)
	}
	brows.Close()
	if err := brows.Err(); err != nil {
		return d, err
	}

	ptrows, err := pool.Query(ctx, `
		select id, member_id, kind, delta_points, points_after, payment_id, actor, note, created_at
		from member_point_txns where member_id=$1 order by id desc limit 50`, id)
	if err != nil {
		return d, err
	}
	for ptrows.Next() {
		var t PointTxn
		if err := ptrows.Scan(&t.ID, &t.MemberID, &t.Kind, &t.DeltaPoints, &t.PointsAfter,
			&t.PaymentID, &t.Actor, &t.Note, &t.CreatedAt); err != nil {
			ptrows.Close()
			return d, err
		}
		d.PointTxns = append(d.PointTxns, t)
	}
	ptrows.Close()
	if err := ptrows.Err(); err != nil {
		return d, err
	}

	urows, err := pool.Query(ctx, `
		select u.id, u.member_pass_id, mp.plan_name, u.member_id, m.name, m.phone,
		       u.order_id, u.payment_id, u.business_day, u.cups, u.saved_cents, u.recognized_cents, u.voided_at, u.created_at
		from member_pass_usages u
		join member_passes mp on mp.id = u.member_pass_id
		join members m on m.id = u.member_id
		where u.member_id=$1 and u.voided_at is null
		order by u.id desc limit 50`, id)
	if err != nil {
		return d, err
	}
	defer urows.Close()
	for urows.Next() {
		var u PassUsage
		if err := urows.Scan(&u.ID, &u.PassID, &u.PlanName, &u.MemberID, &u.MemberName, &u.MemberPhone,
			&u.OrderID, &u.PaymentID, &u.BusinessDay, &u.Cups, &u.SavedCents, &u.RecognizedCents, &u.VoidedAt, &u.CreatedAt); err != nil {
			return d, err
		}
		d.PassUsages = append(d.PassUsages, u)
	}
	return d, urows.Err()
}

// SaveMemberTx 在已有事务中新建或编辑会员档案，供 SaveMember 与 POS 原子建档开卡复用。
// 新建未指定等级时自动归入门槛最低的启用等级，未填卡号则自动生成 M000001；新建与修改均同事务记录营运流水。
func SaveMemberTx(ctx context.Context, tx pgx.Tx, m Member) (int64, error) {
	name, phone, no, bd, note, err := validateMemberFields(m.Name, m.Phone, m.MemberNo, m.Birthday, m.Note)
	if err != nil {
		return 0, err
	}

	var tierID *int64
	var tierName string
	if m.TierID != nil && *m.TierID > 0 {
		err := tx.QueryRow(ctx, `select name from member_tiers where id=$1`, *m.TierID).Scan(&tierName)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, platform.UserErr("所选会员等级不存在")
		}
		if err != nil {
			return 0, err
		}
		tid := *m.TierID
		tierID = &tid
	} else {
		var defaultTierID int64
		err := tx.QueryRow(ctx, `select id, name from member_tiers where active order by min_spent_cents asc, sort_order asc, id asc limit 1`).
			Scan(&defaultTierID, &tierName)
		if err == nil {
			tierID = &defaultTierID
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return 0, err
		}
	}

	if m.ID == 0 {
		var id int64
		if err := tx.QueryRow(ctx, `
			insert into members (member_no, name, phone, tier_id, birthday, note, active)
			values ($1,$2,$3,$4,$5,$6,$7) returning id`,
			no, name, phone, tierID, bd, note, m.Active).Scan(&id); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				if strings.Contains(pgErr.ConstraintName, "no") {
					return 0, platform.UserErr("该会员卡号已被使用")
				}
				return 0, platform.UserErr("该手机号已注册会员")
			}
			return 0, err
		}
		if no == "" {
			for attempt := 0; attempt < 20; attempt++ {
				autoNo := fmt.Sprintf("M%06d", id)
				if attempt > 0 {
					autoNo = fmt.Sprintf("M%06d-%d", id, attempt)
				}
				sp, spErr := tx.Begin(ctx)
				if spErr != nil {
					return 0, spErr
				}
				_, uerr := sp.Exec(ctx, `update members set member_no=$2 where id=$1`, id, autoNo)
				if uerr == nil {
					if cerr := sp.Commit(ctx); cerr != nil {
						return 0, cerr
					}
					break
				}
				_ = sp.Rollback(ctx)
				var pgErr *pgconn.PgError
				if errors.As(uerr, &pgErr) && pgErr.Code == "23505" && attempt < 19 {
					continue
				}
				return 0, uerr
			}
		}
		if err := platform.LogOperation(ctx, tx, platform.OpMemberCreate, platform.MemberSubject(name, phone), "新建会员档案"); err != nil {
			return 0, err
		}
		return id, nil
	}

	ct, err := tx.Exec(ctx, `
		update members
		set member_no=$2, name=$3, phone=$4, tier_id=$5, birthday=$6, note=$7, active=$8, updated_at=now()
		where id=$1`,
		m.ID, no, name, phone, tierID, bd, note, m.Active)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			if strings.Contains(pgErr.ConstraintName, "no") {
				return 0, platform.UserErr("该会员卡号已被使用")
			}
			return 0, platform.UserErr("该手机号已被其他会员占用")
		}
		return 0, err
	}
	if ct.RowsAffected() == 0 {
		return 0, platform.UserErr("找不到这个会员")
	}

	statusText := "启用"
	if !m.Active {
		statusText = "停用"
	}
	detail := fmt.Sprintf("更新会员资料 · 等级 %s · %s", tierName, statusText)
	if no != "" {
		detail += " · 卡号 " + no
	}
	if err := platform.LogOperation(ctx, tx, platform.OpMemberUpdate, platform.MemberSubject(name, phone), detail); err != nil {
		return 0, err
	}
	return m.ID, nil
}

func SaveMember(ctx context.Context, pool *pgxpool.Pool, m Member) (int64, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	id, err := SaveMemberTx(ctx, tx, m)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return id, nil
}

func QuickCreateMember(ctx context.Context, pool *pgxpool.Pool, name, phone string) (int64, error) {
	return SaveMember(ctx, pool, Member{Name: name, Phone: phone, Active: true})
}

func ToggleMember(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var name, phone string
	var active bool
	err = tx.QueryRow(ctx, `update members set active = not active, updated_at = now() where id=$1 returning name, phone, active`, id).
		Scan(&name, &phone, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return err
	}
	detail := "停用会员"
	if active {
		detail = "启用会员"
	}
	if err := platform.LogOperation(ctx, tx, platform.OpMemberUpdate, platform.MemberSubject(name, phone), detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
