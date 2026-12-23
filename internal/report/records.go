package report

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/loyalty"
	"pourops/internal/platform"
	"pourops/internal/pos"
)

const recordPageSize = 50

type RecordOption struct{ Value, Label string }

type RecordsPage struct {
	Mode string // orders | order | operations

	Status   string
	Statuses []RecordOption
	Orders   []RecordOrder

	Order     *RecordOrder
	Checkouts []RecordCheckout
	Unpaid    []RecordItem
	Unlinked  []RecordItem

	Kind   string
	Kinds  []RecordOption
	Events []LedgerEvent

	PrevURL string
	NextURL string
}

type RecordFreeFlow struct {
	ID                 int64
	RuleName           string
	UnitPriceCents     int64
	TotalPaidCents     int64
	AllowedTaps        string
	MaxUnitCents       int64
	Status             string
	StartedAt          time.Time
	ExpiresAt          time.Time
	EndedAt            *time.Time
	Actor              string
	Note               string
	RecordedCups       int
	RecordedML         int
	RecordedGrossCents int64
}

func (f RecordFreeFlow) TotalPaidText() string     { return platform.MoneyText64(f.TotalPaidCents) }
func (f RecordFreeFlow) RecordedGrossText() string { return platform.MoneyText64(f.RecordedGrossCents) }
func (f RecordFreeFlow) StartedText() string       { return platform.DateTimeText(&f.StartedAt) }
func (f RecordFreeFlow) ExpiresText() string       { return platform.DateTimeText(&f.ExpiresAt) }
func (f RecordFreeFlow) EndedText() string {
	if f.EndedAt == nil {
		if f.Status != "ended" && !f.ExpiresAt.IsZero() && !time.Now().Before(f.ExpiresAt) {
			return "已到期未清台"
		}
		return "进行中"
	}
	return platform.DateTimeText(f.EndedAt)
}
func (f RecordFreeFlow) StatusText() string {
	if f.Status == "ended" {
		return "已结束"
	}
	if !f.ExpiresAt.IsZero() && !time.Now().Before(f.ExpiresAt) {
		return "已到期"
	}
	return "生效中"
}
func (f RecordFreeFlow) RestrictionText() string {
	return loyalty.DiscountRule{
		Kind:         "free_flow",
		AllowedTaps:  f.AllowedTaps,
		MaxUnitCents: int(f.MaxUnitCents),
	}.FreeFlowRestrictionText()
}

type RecordOrder struct {
	ID         int64
	Spot       string
	OpenedAt   time.Time
	ClosedAt   *time.Time
	Total      int64
	Gross      int64
	Discount   int64
	Paid       int64
	Pending    int64
	Refunded   int64
	MemberName string
	Status     string
	FreeFlows  []RecordFreeFlow
}

func (o RecordOrder) Label() string { return pos.SpotLabel(o.Spot) }

// 金额统一用 int64 + MoneyText64，避免大额订单在 32 位转换或格式化时截断。
func (o RecordOrder) TotalText() string    { return platform.MoneyText64(o.Total) }
func (o RecordOrder) GrossText() string    { return platform.MoneyText64(o.Gross) }
func (o RecordOrder) DiscountText() string { return platform.MoneyText64(o.Discount) }
func (o RecordOrder) PaidText() string     { return platform.MoneyText64(o.Paid) }
func (o RecordOrder) PendingText() string  { return platform.MoneyText64(o.Pending) }
func (o RecordOrder) RefundedText() string { return platform.MoneyText64(o.Refunded) }
func (o RecordOrder) HasDiscount() bool    { return o.Discount > 0 }
func (o RecordOrder) HasRefund() bool      { return o.Refunded > 0 }

func (o RecordOrder) OpenedText() string {
	return platform.DateTimeText(&o.OpenedAt)
}

func (o RecordOrder) ClosedText() string {
	if o.ClosedAt == nil {
		return "未结"
	}
	return platform.DateTimeText(o.ClosedAt)
}

func (o RecordOrder) StatusText() string {
	switch o.Status {
	case "settled":
		return "已结"
	case "partial":
		return "部分结"
	default:
		return "未结"
	}
}

type RecordItem struct {
	ID              int64
	Kind            string
	Name            string
	UnitCents       int64
	Qty             int
	ML              int
	DiscountCents   int64
	PaidCents       *int64
	PassRedeemedQty int
	FreeFlowID      *int64
	PaidAt          *time.Time
	PaymentID       *int64
}

func (i RecordItem) Amount() int64 { return i.UnitCents * int64(i.Qty) }
func (i RecordItem) NetAmount() int64 {
	if i.PaidCents != nil {
		return *i.PaidCents
	}
	return i.Amount()
}
func (i RecordItem) AmountText() string    { return platform.MoneyText64(i.Amount()) }
func (i RecordItem) NetAmountText() string { return platform.MoneyText64(i.NetAmount()) }
func (i RecordItem) QtyText() string       { return "×" + strconv.Itoa(i.Qty) }

func (i RecordItem) KindText() string {
	switch i.Kind {
	case "beer":
		return "桶装"
	case "retail":
		return "零售"
	case "free_flow":
		return "畅饮"
	}
	return i.Kind
}

func (i RecordItem) Detail() string {
	if i.Kind == "beer" && i.ML > 0 {
		return strconv.Itoa(i.ML) + "ml/杯 · " + platform.MoneyText64(i.UnitCents)
	}
	return platform.MoneyText64(i.UnitCents)
}

type RecordPayment struct {
	ID               int64
	Amount           int64
	Gross            int64
	Discount         int64
	FreeFlowDiscount int64
	BalancePaid      int64
	ExternalPaid     int64
	Items            int
	Actor            string
	Method           string
	Provider         string
	Reference        string
	DiscountLabel    string
	DiscountNote     string
	MemberName       string
	PointsSpent      int
	PointsEarned     int
	PassCups         int
	RefundedCents    int64
	RefundedAt       *time.Time
	CanRefund        bool
	CreatedAt        time.Time
}

func (p RecordPayment) AmountText() string           { return platform.MoneyText64(p.Amount) }
func (p RecordPayment) GrossText() string            { return platform.MoneyText64(p.Gross) }
func (p RecordPayment) DiscountText() string         { return platform.MoneyText64(p.Discount) }
func (p RecordPayment) FreeFlowDiscountText() string { return platform.MoneyText64(p.FreeFlowDiscount) }
func (p RecordPayment) EffectiveDiscount() int64 {
	return max(int64(0), p.Discount-p.FreeFlowDiscount)
}
func (p RecordPayment) EffectiveDiscountText() string {
	return platform.MoneyText64(p.EffectiveDiscount())
}
func (p RecordPayment) HasEffectiveDiscount() bool { return p.EffectiveDiscount() > 0 }
func (p RecordPayment) BalancePaidText() string    { return platform.MoneyText64(p.BalancePaid) }
func (p RecordPayment) ExternalPaidText() string   { return platform.MoneyText64(p.ExternalPaid) }
func (p RecordPayment) HasDiscount() bool          { return p.Discount > 0 || p.DiscountLabel != "" }
func (p RecordPayment) MethodText() string         { return pos.PayMethodLabel(p.Method) }
func (p RecordPayment) MethodLabel() string        { return pos.PayMethodLabel(p.Method) }
func (p RecordPayment) IsRefunded() bool           { return p.RefundedAt != nil }
func (p RecordPayment) RefundedText() string       { return platform.MoneyText64(p.RefundedCents) }
func (p RecordPayment) RefundedAtText() string     { return platform.DateTimeText(p.RefundedAt) }
func (p RecordPayment) CreatedText() string {
	return platform.DateTimeText(&p.CreatedAt)
}

func (p RecordPayment) ActorText() string {
	if p.Actor == "" {
		return "未记录"
	}
	return p.Actor
}

type RecordCheckout struct {
	Payment RecordPayment
	Items   []RecordItem
}

type LedgerEvent struct {
	ID         int64
	OccurredAt time.Time
	Kind       string
	Subject    string
	Detail     string
	Actor      string
}

func (e LedgerEvent) OccurredText() string {
	return platform.DateTimeText(&e.OccurredAt)
}

func (e LedgerEvent) ActorText() string {
	if e.Actor == "" {
		return "未记录"
	}
	return e.Actor
}

func buildRecordKinds() []RecordOption {
	out := make([]RecordOption, 0, len(platform.OpKindOptions))
	for _, opt := range platform.OpKindOptions {
		out = append(out, RecordOption{Value: opt.Value, Label: opt.Label})
	}
	return out
}

var RecordKinds = buildRecordKinds()

var RecordKindOptions = append([]RecordOption{{"", "全部"}}, RecordKinds...)

func RecordKindLabel(v string) string {
	for _, k := range RecordKinds {
		if k.Value == v {
			return k.Label
		}
	}
	return v
}

func (e LedgerEvent) KindText() string { return RecordKindLabel(e.Kind) }

var RecordOrderStatuses = []RecordOption{
	{"", "全部"},
	{"unsettled", "未结"},
	{"partial", "部分结"},
	{"settled", "已结"},
}

func validOrderStatus(v string) bool {
	switch v {
	case "", "unsettled", "partial", "settled":
		return true
	}
	return false
}

func validOperationKind(v string) bool {
	if v == "" {
		return true
	}
	for _, k := range RecordKinds {
		if k.Value == v {
			return true
		}
	}
	return false
}

// 单价 × 数量按 bigint 相乘后再聚合，避免 int32 溢出把大额订单算成负数；
// 畅饮活动内的 0 元记账啤酒不计入原价 gross（畅饮费已单独计入），保证 Gross - Discount == Total 恒成立。
const recordItemsAgg = `
	select (sum(coalesce(paid_cents, unit_cents::bigint * qty)))::bigint as total,
	       (sum(unit_cents::bigint * qty) filter (where kind <> 'beer' or free_flow_id is null))::bigint as gross,
	       (sum(discount_cents) filter (where free_flow_id is null))::bigint as discount,
	       (sum(unit_cents::bigint * qty) filter (where paid_at is null))::bigint as pending
	from order_items where order_id = o.id`

const recordPaysAgg = `
	select (sum(amount_cents) filter (where refunded_at is null))::bigint as paid,
	       count(*)::int as pays,
	       (sum(refunded_cents))::bigint as refunded
	from payments where order_id = o.id`

const recordOrderCols = `
	coalesce(s.total, 0)::bigint as total,
	coalesce(s.gross, 0)::bigint as gross,
	coalesce(s.discount, 0)::bigint as discount,
	coalesce(s.pending, 0)::bigint as pending,
	coalesce(p.paid, 0)::bigint as paid,
	coalesce(p.refunded, 0)::bigint as refunded,
	coalesce(m.name, '') as member_name,
	case when o.closed_at is not null then 'settled'
	     when coalesce(p.pays, 0) > 0 then 'partial'
	     else 'unsettled' end as status`

const recordDetailSelect = `
	select o.id, o.spot, o.opened_at, o.closed_at,` + recordOrderCols + `
	from orders o
	left join members m on m.id = o.member_id
	left join lateral (` + recordItemsAgg + `) s on true
	left join lateral (` + recordPaysAgg + `) p on true
	where o.id = $1`

func scanRecordOrder(row pgx.Row) (RecordOrder, error) {
	var o RecordOrder
	err := row.Scan(&o.ID, &o.Spot, &o.OpenedAt, &o.ClosedAt, &o.Total, &o.Gross, &o.Discount, &o.Pending, &o.Paid, &o.Refunded, &o.MemberName, &o.Status)
	return o, err
}

func parseOrderBeforeCursor(raw string) int64 {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func parseEventCursor(raw string) (*time.Time, int64) {
	tsStr, idStr, ok := strings.Cut(strings.TrimSpace(raw), "_")
	if !ok {
		return nil, 0
	}
	nanos, err1 := strconv.ParseInt(tsStr, 10, 64)
	id, err2 := strconv.ParseInt(idStr, 10, 64)
	if err1 != nil || err2 != nil || id <= 0 {
		return nil, 0
	}
	t := time.Unix(0, nanos).UTC()
	return &t, id
}

func formatEventCursor(at time.Time, id int64) string {
	return fmt.Sprintf("%d_%d", at.UTC().UnixNano(), id)
}

func beginReadOnlyTimeoutTx(ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func recordCursorListQuery(status string, beforeID int64) (string, []any) {
	conds := make([]string, 0, 2)
	args := make([]any, 0, 2)
	switch status {
	case "":
	case "settled":
		conds = append(conds, "o.closed_at is not null")
	case "partial":
		conds = append(conds, "o.closed_at is null and exists (select 1 from payments p where p.order_id = o.id)")
	default:
		conds = append(conds, "o.closed_at is null and not exists (select 1 from payments p where p.order_id = o.id)")
	}
	if beforeID > 0 {
		args = append(args, beforeID)
		conds = append(conds, fmt.Sprintf("o.id < $%d", len(args)))
	}
	whereClause := ""
	if len(conds) > 0 {
		whereClause = "where " + strings.Join(conds, "\n\t\t  and ")
	}
	args = append(args, recordPageSize+1)
	limitParam := fmt.Sprintf("$%d", len(args))
	q := `
	with page as (
		select o.id, o.spot, o.opened_at, o.closed_at, o.member_id
		from orders o
		` + whereClause + `
		order by o.id desc
		limit ` + limitParam + `
	)
	select o.id, o.spot, o.opened_at, o.closed_at,` + recordOrderCols + `
	from page o
	left join members m on m.id = o.member_id
	left join lateral (` + recordItemsAgg + `) s on true
	left join lateral (` + recordPaysAgg + `) p on true
	order by o.id desc`
	return q, args
}

func ListRecordOrdersCursor(ctx context.Context, pool *pgxpool.Pool, status string, beforeID int64) ([]RecordOrder, bool, error) {
	tx, err := beginReadOnlyTimeoutTx(ctx, pool)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)
	query, args := recordCursorListQuery(status, beforeID)
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []RecordOrder
	for rows.Next() {
		o, err := scanRecordOrder(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasNext := len(out) > recordPageSize
	if hasNext {
		out = out[:recordPageSize]
	}
	return out, hasNext, nil
}

func LoadRecordDetail(ctx context.Context, pool *pgxpool.Pool, id int64) (RecordOrder, []RecordCheckout, []RecordItem, []RecordItem, error) {
	tx, err := beginReadOnlyTimeoutTx(ctx, pool)
	if err != nil {
		return RecordOrder{}, nil, nil, nil, err
	}
	defer tx.Rollback(ctx)

	o, err := scanRecordOrder(tx.QueryRow(ctx, recordDetailSelect, id))
	if err != nil {
		return o, nil, nil, nil, err
	}
	ffRows, err := tx.Query(ctx, `
		select ff.id, ff.rule_name, ff.unit_price_cents::bigint, ff.total_paid_cents::bigint,
		       ff.allowed_taps, ff.max_unit_cents::bigint, ff.status,
		       ff.started_at, ff.expires_at, ff.ended_at, ff.actor, ff.note,
		       coalesce(sum(oi.qty) filter (where oi.kind='beer' and oi.paid_at is not null), 0)::int,
		       coalesce(sum(oi.ml * oi.qty) filter (where oi.kind='beer' and oi.paid_at is not null), 0)::int,
		       coalesce(sum(oi.unit_cents::bigint * oi.qty::bigint) filter (where oi.kind='beer' and oi.paid_at is not null), 0)::bigint
		from order_free_flows ff
		left join order_items oi on oi.free_flow_id = ff.id
		where ff.order_id=$1
		group by ff.id
		order by ff.id`, id)
	if err != nil {
		return o, nil, nil, nil, err
	}
	for ffRows.Next() {
		var ff RecordFreeFlow
		if err := ffRows.Scan(&ff.ID, &ff.RuleName, &ff.UnitPriceCents, &ff.TotalPaidCents,
			&ff.AllowedTaps, &ff.MaxUnitCents, &ff.Status,
			&ff.StartedAt, &ff.ExpiresAt, &ff.EndedAt, &ff.Actor, &ff.Note,
			&ff.RecordedCups, &ff.RecordedML, &ff.RecordedGrossCents); err != nil {
			ffRows.Close()
			return o, nil, nil, nil, err
		}
		o.FreeFlows = append(o.FreeFlows, ff)
	}
	ffRows.Close()
	if err := ffRows.Err(); err != nil {
		return o, nil, nil, nil, err
	}

	prows, err := tx.Query(ctx, `select p.id, p.amount_cents::bigint, coalesce(p.gross_cents, p.amount_cents)::bigint,
		p.discount_cents::bigint, p.free_flow_discount_cents::bigint,
		p.balance_paid_cents::bigint, coalesce(p.external_paid_cents, p.amount_cents)::bigint,
		p.items_count, p.actor, p.method, coalesce(p.provider, ''), coalesce(p.reference, ''),
		p.discount_label, p.discount_note, coalesce(m.name, ''), p.points_spent, p.points_earned,
		coalesce((select sum(u.cups)::int from member_pass_usages u where u.payment_id = p.id), 0),
		p.refunded_cents::bigint, p.refunded_at, p.created_at
		from payments p
		left join members m on m.id = p.member_id
		where p.order_id=$1 order by p.id`, id)
	if err != nil {
		return o, nil, nil, nil, err
	}
	var checkouts []RecordCheckout
	at := make(map[int64]int)
	for prows.Next() {
		var p RecordPayment
		if err := prows.Scan(&p.ID, &p.Amount, &p.Gross, &p.Discount, &p.FreeFlowDiscount, &p.BalancePaid, &p.ExternalPaid,
			&p.Items, &p.Actor, &p.Method, &p.Provider, &p.Reference, &p.DiscountLabel, &p.DiscountNote, &p.MemberName,
			&p.PointsSpent, &p.PointsEarned, &p.PassCups, &p.RefundedCents, &p.RefundedAt, &p.CreatedAt); err != nil {
			prows.Close()
			return o, nil, nil, nil, err
		}
		p.CanRefund = p.RefundedAt == nil
		at[p.ID] = len(checkouts)
		checkouts = append(checkouts, RecordCheckout{Payment: p})
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return o, nil, nil, nil, err
	}

	irows, err := tx.Query(ctx, `select id, kind, name, unit_cents::bigint, qty, ml, discount_cents::bigint,
		paid_cents::bigint, pass_redeemed_qty, free_flow_id, paid_at, payment_id
		from order_items where order_id=$1 order by id`, id)
	if err != nil {
		return o, nil, nil, nil, err
	}
	defer irows.Close()
	var unpaid, unlinked []RecordItem
	for irows.Next() {
		var it RecordItem
		if err := irows.Scan(&it.ID, &it.Kind, &it.Name, &it.UnitCents, &it.Qty, &it.ML,
			&it.DiscountCents, &it.PaidCents, &it.PassRedeemedQty, &it.FreeFlowID, &it.PaidAt, &it.PaymentID); err != nil {
			return o, nil, nil, nil, err
		}
		if it.PaidAt == nil {
			unpaid = append(unpaid, it)
			continue
		}
		if it.PaymentID != nil {
			if i, ok := at[*it.PaymentID]; ok {
				checkouts[i].Items = append(checkouts[i].Items, it)
				continue
			}
		}
		unlinked = append(unlinked, it)
	}
	if err := irows.Err(); err != nil {
		return o, nil, nil, nil, err
	}
	return o, checkouts, unpaid, unlinked, nil
}

// ledgerEventsCursorQuery 使用 4 组静态 SQL 分支，避免 pgx 第 6 次复用 Generic Plan 时因 ($1=” OR kind=$1) 击穿索引。
func ledgerEventsCursorQuery(kind string, beforeAt *time.Time, beforeID int64) (string, []any) {
	limit := recordPageSize + 1
	switch {
	case kind == "" && beforeAt == nil:
		return `select id, occurred_at, kind, subject, detail, actor
			from operation_events
			order by occurred_at desc, id desc
			limit $1`, []any{limit}
	case kind == "" && beforeAt != nil:
		return `select id, occurred_at, kind, subject, detail, actor
			from operation_events
			where (occurred_at, id) < ($1, $2)
			order by occurred_at desc, id desc
			limit $3`, []any{*beforeAt, beforeID, limit}
	case kind != "" && beforeAt == nil:
		return `select id, occurred_at, kind, subject, detail, actor
			from operation_events
			where kind = $1
			order by occurred_at desc, id desc
			limit $2`, []any{kind, limit}
	default:
		return `select id, occurred_at, kind, subject, detail, actor
			from operation_events
			where kind = $1
			  and (occurred_at, id) < ($2, $3)
			order by occurred_at desc, id desc
			limit $4`, []any{kind, *beforeAt, beforeID, limit}
	}
}

func ListLedgerEventsCursor(ctx context.Context, pool *pgxpool.Pool, kind string, beforeAt *time.Time, beforeID int64) ([]LedgerEvent, bool, error) {
	tx, err := beginReadOnlyTimeoutTx(ctx, pool)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)
	query, args := ledgerEventsCursorQuery(kind, beforeAt, beforeID)
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []LedgerEvent
	for rows.Next() {
		var e LedgerEvent
		if err := rows.Scan(&e.ID, &e.OccurredAt, &e.Kind, &e.Subject, &e.Detail, &e.Actor); err != nil {
			return nil, false, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasNext := len(out) > recordPageSize
	if hasNext {
		out = out[:recordPageSize]
	}
	return out, hasNext, nil
}

func recordCursorURL(base string, q url.Values, before string) string {
	cloned := make(url.Values, len(q)+1)
	for k, v := range q {
		cloned[k] = v
	}
	if before != "" {
		cloned.Set("before", before)
	}
	if len(cloned) == 0 {
		return base
	}
	return base + "?" + cloned.Encode()
}
