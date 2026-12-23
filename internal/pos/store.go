package pos

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/catalog"
	"pourops/internal/inventory"
	"pourops/internal/loyalty"
	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/ui"
)

// ---------- 台位 ----------

type Spot struct {
	Key            string // bar-1 / table-3 / temp-1
	Kind           string // bar | table | temp
	Label          string // 吧台 1 / 小桌 3 / 临时 1
	OrderID        int64
	Items          int
	Total          int
	FreeFlowActive bool
	FreeFlowLabel  string
}

func (s Spot) Busy() bool        { return s.Items > 0 || s.FreeFlowActive }
func (s Spot) TotalText() string { return platform.PriceText(s.Total) }

func SpotLabel(key string) string {
	kind, num, ok := strings.Cut(key, "-")
	if !ok {
		return key
	}
	switch kind {
	case "bar":
		return "吧台 " + num
	case "table":
		return "小桌 " + num
	case "temp":
		return "临时 " + num
	}
	return key
}

const (
	defaultBarSpots   = 3
	defaultTableSpots = 4
	defaultTempSpots  = 0
	maxSpotsPerKind   = 50
	maxOrderLineQty   = 999
)

func settingInt(ctx context.Context, pool *pgxpool.Pool, key string, def int) (int, error) {
	var v string
	err := pool.QueryRow(ctx, `select value from store_settings where key=$1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return def, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def, nil
	}
	return max(0, min(n, maxSpotsPerKind)), nil
}

// AddTempSpot 添加一个临时台位：只改计数，最多 50 个，不预建账单。
func AddTempSpot(ctx context.Context, pool *pgxpool.Pool) error {
	return mutateTempCount(ctx, pool, +1)
}

// RemoveTempSpot 减少最后一个临时台位：允许减到 0；最后一个台位有消费记录或付款时阻止删除，空挂单自动清理。
func RemoveTempSpot(ctx context.Context, pool *pgxpool.Pool) error {
	return mutateTempCount(ctx, pool, -1)
}

func mutateTempCount(ctx context.Context, pool *pgxpool.Pool, delta int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `insert into store_settings (key, value, updated_at)
		values ('temp_count', '0', now()) on conflict (key) do nothing`); err != nil {
		return err
	}
	cur := defaultTempSpots
	var v string
	err = tx.QueryRow(ctx, `select value from store_settings where key='temp_count' for update`).Scan(&v)
	if err != nil {
		return err
	}
	if n, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil {
		cur = max(0, min(n, maxSpotsPerKind))
	}
	if delta > 0 {
		if cur >= maxSpotsPerKind {
			return platform.UserErr(fmt.Sprintf("临时台位数量已达上限（最多 %d 个）", maxSpotsPerKind))
		}
	} else {
		if cur <= 0 {
			return platform.UserErr("当前没有可减少的临时台位")
		}
		lastSpot := fmt.Sprintf("temp-%d", cur)
		var openOrderID int64
		var openMemberID *int64
		err = tx.QueryRow(ctx, `select id, member_id from orders where spot=$1 and closed_at is null for update`, lastSpot).Scan(&openOrderID, &openMemberID)
		if err == nil {
			now := time.Now()
			if staleFF, ffErr := loyalty.LoadOrderActiveFreeFlow(ctx, tx, openOrderID, true); ffErr != nil {
				return ffErr
			} else if staleFF != nil {
				if !staleFF.IsExpiredAt(now) {
					return platform.UserErr(fmt.Sprintf("%s 还有进行中的畅饮账单，先结束畅饮再删除台位", SpotLabel(lastSpot)))
				}
				var unpaidCnt int
				if err := tx.QueryRow(ctx, `select count(*)::int from order_items where order_id=$1 and paid_at is null`, openOrderID).Scan(&unpaidCnt); err != nil {
					return err
				}
				if unpaidCnt == 0 {
					if err := expireFreeFlowTx(ctx, tx, SpotLabel(lastSpot), staleFF); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `update orders set closed_at=$2 where id=$1 and closed_at is null`, openOrderID, now); err != nil {
						return err
					}
					openOrderID = 0
				}
			}
			if openOrderID > 0 {
				var busy bool
				if err := tx.QueryRow(ctx, `select exists(select 1 from order_items where order_id=$1)
					or exists(select 1 from payments where order_id=$1)
					or exists(select 1 from order_free_flows where order_id=$1)`, openOrderID).Scan(&busy); err != nil {
					return err
				}
				if busy {
					return platform.UserErr(fmt.Sprintf("%s 还有未结账单，先结清再删除台位", SpotLabel(lastSpot)))
				}
				if openMemberID != nil {
					return platform.UserErr(fmt.Sprintf("%s 已绑定会员，请先处理该台位再删除", SpotLabel(lastSpot)))
				}
				if _, err := tx.Exec(ctx, `delete from orders where id=$1`, openOrderID); err != nil {
					return err
				}
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `insert into store_settings (key, value, updated_at) values ('temp_count', $1, now())
		on conflict (key) do update set value = $1, updated_at = now()`, strconv.Itoa(cur+delta)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ShrinkFixedSpotsCheckTx 供 settings.SettingsStore.SetSpotsShrinkChecker 注入的固定台位缩容校验回调：
// 复用 POS 自身的到期畅饮自动关单与营运流水逻辑，阻止缩容存在未结商品/活跃未过期畅饮/已付记录/已绑会员空单的超界台位，
// 仅清理无任何关联记录且未绑会员的纯空单。
func ShrinkFixedSpotsCheckTx(ctx context.Context, tx pgx.Tx, maxBar, maxTable int) error {
	type openSpotOrder struct {
		id       int64
		spot     string
		memberID *int64
	}
	rows, err := tx.Query(ctx, `select id, spot, member_id from orders
		where closed_at is null and (spot like 'bar-%' or spot like 'table-%')
		order by id for update`)
	if err != nil {
		return err
	}
	var opens []openSpotOrder
	for rows.Next() {
		var o openSpotOrder
		if err := rows.Scan(&o.id, &o.spot, &o.memberID); err != nil {
			rows.Close()
			return err
		}
		opens = append(opens, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	now := time.Now()
	for _, o := range opens {
		kind, num, ok := strings.Cut(o.spot, "-")
		n, convErr := strconv.Atoi(num)
		if !ok || convErr != nil || n < 1 || o.spot != kind+"-"+strconv.Itoa(n) {
			continue
		}
		if (kind == "bar" && n > maxBar) || (kind == "table" && n > maxTable) {
			lbl := SpotLabel(o.spot)
			activeFF, ffErr := loyalty.LoadOrderActiveFreeFlow(ctx, tx, o.id, true)
			if ffErr != nil {
				return ffErr
			}
			if activeFF != nil {
				if !activeFF.IsExpiredAt(now) {
					return platform.UserErrf("%s 还有进行中的畅饮账单，请先结束畅饮再调小数量", lbl)
				}
				var unpaidCnt int
				if err := tx.QueryRow(ctx, `select count(*)::int from order_items where order_id=$1 and paid_at is null`, o.id).Scan(&unpaidCnt); err != nil {
					return err
				}
				if unpaidCnt > 0 {
					return platform.UserErrf("%s 还有未结账单，请先结清再调小数量", lbl)
				}
				if err := expireFreeFlowTx(ctx, tx, lbl, activeFF); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `update orders set closed_at=$2 where id=$1 and closed_at is null`, o.id, now); err != nil {
					return err
				}
				continue
			}

			var busy bool
			if err := tx.QueryRow(ctx, `select exists(select 1 from order_items where order_id=$1)
				or exists(select 1 from payments where order_id=$1)
				or exists(select 1 from order_free_flows where order_id=$1)`, o.id).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return platform.UserErrf("%s 还有未结账单，请先结清再调小数量", lbl)
			}
			if o.memberID != nil {
				return platform.UserErrf("%s 已绑定会员，请先处理该台位再调小数量", lbl)
			}
			if _, err := tx.Exec(ctx, `delete from orders where id=$1`, o.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// ListSpots 把固定吧台、固定小桌、临时台位和各自未结账单凑成一张台位表。
func ListSpots(ctx context.Context, pool *pgxpool.Pool) ([]Spot, error) {
	bar, err := settingInt(ctx, pool, "bar_count", defaultBarSpots)
	if err != nil {
		return nil, err
	}
	table, err := settingInt(ctx, pool, "table_count", defaultTableSpots)
	if err != nil {
		return nil, err
	}
	temp, err := settingInt(ctx, pool, "temp_count", defaultTempSpots)
	if err != nil {
		return nil, err
	}
	out := make([]Spot, 0, bar+table+temp)
	for i := 1; i <= bar; i++ {
		key := fmt.Sprintf("bar-%d", i)
		out = append(out, Spot{Key: key, Kind: "bar", Label: SpotLabel(key)})
	}
	for i := 1; i <= table; i++ {
		key := fmt.Sprintf("table-%d", i)
		out = append(out, Spot{Key: key, Kind: "table", Label: SpotLabel(key)})
	}
	for i := 1; i <= temp; i++ {
		key := fmt.Sprintf("temp-%d", i)
		out = append(out, Spot{Key: key, Kind: "temp", Label: SpotLabel(key)})
	}

	rows, err := pool.Query(ctx, `
		select o.spot, o.id,
		       coalesce(sum(i.qty) filter (where i.paid_at is null), 0)::int,
		       coalesce(sum(i.unit_cents::bigint * i.qty::bigint) filter (where i.paid_at is null), 0)::bigint,
		       ff.id is not null,
		       coalesce(ff.rule_name || ' · 单人畅饮', '')
		from orders o
		left join order_items i on i.order_id = o.id
		left join order_free_flows ff on ff.order_id = o.id and ff.status = 'active' and ff.expires_at > now()
		where o.closed_at is null
		group by o.spot, o.id, ff.id, ff.rule_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := map[string]Spot{}
	for rows.Next() {
		var sp Spot
		var total64 int64
		if err := rows.Scan(&sp.Key, &sp.OrderID, &sp.Items, &total64, &sp.FreeFlowActive, &sp.FreeFlowLabel); err != nil {
			return nil, err
		}
		sp.Total = int(total64)
		open[sp.Key] = sp
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, sp := range out {
		if o, ok := open[sp.Key]; ok {
			out[i].OrderID, out[i].Items, out[i].Total = o.OrderID, o.Items, o.Total
			out[i].FreeFlowActive, out[i].FreeFlowLabel = o.FreeFlowActive, o.FreeFlowLabel
		}
	}
	return out, nil
}

// EnsureOrder 给台位开一张未结账单；已经在用就返回那张。
func EnsureOrder(ctx context.Context, pool *pgxpool.Pool, key string) (int64, error) {
	kind, num, ok := strings.Cut(key, "-")
	n, err := strconv.Atoi(num)
	if !ok || err != nil || n < 1 || key != kind+"-"+strconv.Itoa(n) {
		return 0, platform.UserErr("没有这个台位")
	}
	var def int
	switch kind {
	case "bar":
		def = defaultBarSpots
	case "table":
		def = defaultTableSpots
	case "temp":
		def = defaultTempSpots
	default:
		return 0, platform.UserErr("没有这个台位")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	limit := def
	var rawLimit string
	err = tx.QueryRow(ctx, `select value from store_settings where key=$1 for share`, kind+"_count").Scan(&rawLimit)
	if err == nil {
		if v, convErr := strconv.Atoi(strings.TrimSpace(rawLimit)); convErr == nil && v >= 0 {
			limit = min(v, maxSpotsPerKind)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if n > limit {
		return 0, platform.UserErr("没有这个台位")
	}

	var id int64
	err = tx.QueryRow(ctx, `select id from orders where spot=$1 and closed_at is null for update`, key).Scan(&id)
	if err == nil {
		// 昨日畅饮已过 07:00 且无未结商品时，ListSpots 将台位显示为空台；自动结算到期畅饮并关闭旧单，
		// 避免新客点空台却 silently 复用昨日旧单并继承上一位顾客绑定的会员。
		now := time.Now()
		ff, ffErr := loyalty.LoadOrderActiveFreeFlow(ctx, tx, id, true)
		if ffErr != nil {
			return 0, ffErr
		}
		if ff != nil && ff.IsExpiredAt(now) {
			var unpaidCnt int
			if err := tx.QueryRow(ctx, `select count(*)::int from order_items where order_id=$1 and paid_at is null`, id).Scan(&unpaidCnt); err != nil {
				return 0, err
			}
			if unpaidCnt == 0 {
				if err := expireFreeFlowTx(ctx, tx, SpotLabel(key), ff); err != nil {
					return 0, err
				}
				if _, err := tx.Exec(ctx, `update orders set closed_at=$2 where id=$1 and closed_at is null`, id, now); err != nil {
					return 0, err
				}
				id = 0
			}
		}
		if id > 0 {
			return id, tx.Commit(ctx)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	err = tx.QueryRow(ctx, `insert into orders (spot) values ($1)
		on conflict (spot) where closed_at is null do nothing returning id`, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// 并发下别人刚建好，读回来
		err = tx.QueryRow(ctx, `select id from orders where spot=$1 and closed_at is null`, key).Scan(&id)
	}
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

// ---------- 账单 ----------

type OrderItem struct {
	ID              int64
	Kind            string // beer | retail | free_flow
	Name            string
	TapNo           string
	UnitCents       int
	Qty             int
	ML              int
	DiscountCents   int
	PaidCents       *int
	PassRedeemedQty int
	FreeFlowID      *int64
}

func (i OrderItem) Amount() int { return i.UnitCents * i.Qty }
func (i OrderItem) NetAmount() int {
	if i.PaidCents != nil {
		return *i.PaidCents
	}
	return i.Amount()
}
func (i OrderItem) AmountText() string    { return platform.PriceText(i.Amount()) }
func (i OrderItem) NetAmountText() string { return platform.PriceText(i.NetAmount()) }
func (i OrderItem) QtyText() string       { return fmt.Sprintf("×%d", i.Qty) }
func (i OrderItem) Detail() string {
	switch {
	case i.Kind == "beer" && i.ML > 0:
		return fmt.Sprintf("%dml/杯 · %s", i.ML, platform.PriceText(i.UnitCents))
	case i.Kind == "free_flow":
		return fmt.Sprintf("单人畅饮 · %s", platform.PriceText(i.UnitCents))
	default:
		return platform.PriceText(i.UnitCents)
	}
}

type OrderView struct {
	ID       int64
	Spot     string
	Label    string
	Closed   bool
	MemberID *int64
	Member   *loyalty.MemberSnapshot
	FreeFlow *loyalty.FreeFlowSession
	Unpaid   []OrderItem
	Paid     []OrderItem
	Total    int
}

// ItemGroup 把同一款酒的不同杯型并在一条账单里显示，钱各自按杯型算。
type ItemGroup struct {
	Name  string
	Lines []OrderItem
}

func (g ItemGroup) Total() int {
	sum := 0
	for _, l := range g.Lines {
		sum += l.Amount()
	}
	return sum
}

func (g ItemGroup) TotalText() string { return platform.PriceText(g.Total()) }

// UnpaidGroups 未结行按酒名合并（同款酒的 150ml 和 500ml 归到一条）。
func (o OrderView) UnpaidGroups() []ItemGroup {
	groups := make([]ItemGroup, 0, len(o.Unpaid))
	at := make(map[string]int, len(o.Unpaid))
	for _, it := range o.Unpaid {
		if i, ok := at[it.Name]; ok {
			groups[i].Lines = append(groups[i].Lines, it)
			continue
		}
		at[it.Name] = len(groups)
		groups = append(groups, ItemGroup{Name: it.Name, Lines: []OrderItem{it}})
	}
	return groups
}

func (o OrderView) TotalText() string { return platform.PriceText(o.Total) }

func LoadOrder(ctx context.Context, pool *pgxpool.Pool, id int64) (OrderView, error) {
	var o OrderView
	err := pool.QueryRow(ctx, `select id, spot, closed_at is not null, member_id from orders where id=$1`, id).
		Scan(&o.ID, &o.Spot, &o.Closed, &o.MemberID)
	o.Label = SpotLabel(o.Spot)
	if err != nil {
		return o, err
	}
	if o.MemberID != nil && *o.MemberID > 0 {
		if snap, merr := loyalty.LoadCheckoutMemberSnapshot(ctx, pool, *o.MemberID, 0, time.Now(), false); merr == nil {
			o.Member = snap
		}
	}
	ff, err := loyalty.LoadOrderActiveFreeFlow(ctx, pool, id, false)
	if err != nil {
		return o, err
	}
	o.FreeFlow = ff
	rows, err := pool.Query(ctx, `select i.id, i.kind, i.name, i.unit_cents, i.qty, i.ml, i.paid_at is null,
		i.discount_cents, i.paid_cents, i.pass_redeemed_qty,
		coalesce(nullif(i.tap_no, ''), coalesce(b.no, '')), i.free_flow_id
		from order_items i
		left join kegs k on i.kind='beer' and k.id=i.ref_id
		left join beers b on b.id=k.beer_id
		where i.order_id=$1 order by i.id`, id)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	for rows.Next() {
		var it OrderItem
		var unpaid bool
		if err := rows.Scan(&it.ID, &it.Kind, &it.Name, &it.UnitCents, &it.Qty, &it.ML, &unpaid,
			&it.DiscountCents, &it.PaidCents, &it.PassRedeemedQty, &it.TapNo, &it.FreeFlowID); err != nil {
			return o, err
		}
		if unpaid {
			o.Unpaid = append(o.Unpaid, it)
			o.Total += it.Amount()
		} else {
			o.Paid = append(o.Paid, it)
		}
	}
	return o, rows.Err()
}

// BindOrderMember 给未结台位账单绑定或解绑默认会员（memberID <= 0 表示解绑），并同事务记录营运审计流水。
func BindOrderMember(ctx context.Context, pool *pgxpool.Pool, orderID, memberID int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	spotKey, err := lockOpenOrder(ctx, tx, orderID)
	if err != nil {
		return err
	}
	spotLbl := SpotLabel(spotKey)
	if memberID <= 0 {
		if _, err := tx.Exec(ctx, `update orders set member_id = null where id=$1`, orderID); err != nil {
			return err
		}
		if err := platform.LogOperation(ctx, tx, platform.OpOrderBindMember, spotLbl,
			fmt.Sprintf("订单 #%d 解绑会员（切回散客）", orderID)); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var name, phone string
	var active bool
	err = tx.QueryRow(ctx, `select name, phone, active from members where id=$1`, memberID).Scan(&name, &phone, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return err
	}
	if !active {
		return platform.UserErr("该会员已停用，无法绑定")
	}
	if _, err := tx.Exec(ctx, `update orders set member_id = $2 where id=$1`, orderID, memberID); err != nil {
		return err
	}
	if err := platform.LogOperation(ctx, tx, platform.OpOrderBindMember, spotLbl,
		fmt.Sprintf("订单 #%d 绑定会员 %s", orderID, platform.MemberSubject(name, phone))); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockOpenOrder 锁住未结账单：加购、改量、结账都排这同一把行锁，返回台位 key。
func lockOpenOrder(ctx context.Context, tx pgx.Tx, orderID int64) (string, error) {
	var spotKey string
	err := tx.QueryRow(ctx, `select spot from orders where id=$1 and closed_at is null for update`, orderID).Scan(&spotKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", platform.UserErr("这张单已经结了")
	}
	return spotKey, err
}

func upsertOrderItemTx(ctx context.Context, tx pgx.Tx, orderID int64, kind string, refID int64, name, tapNo string, price, ml int) error {
	var existingQty int
	err := tx.QueryRow(ctx, `select qty from order_items
		where order_id=$1 and paid_at is null and kind=$2 and ref_id=$3 and unit_cents=$4 and ml=$5
		for update`, orderID, kind, refID, price, ml).Scan(&existingQty)
	if err == nil {
		if existingQty >= maxOrderLineQty {
			return platform.UserErr(fmt.Sprintf("单行数量最多 %d 份", maxOrderLineQty))
		}
		_, err := tx.Exec(ctx, `update order_items
			set qty = qty + 1,
			    tap_no = case when $6 <> '' then $6 else tap_no end
			where order_id=$1 and paid_at is null and kind=$2 and ref_id=$3 and unit_cents=$4 and ml=$5`,
			orderID, kind, refID, price, ml, tapNo)
		return err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	_, err = tx.Exec(ctx, `insert into order_items (order_id, kind, ref_id, name, tap_no, unit_cents, ml)
		values ($1, $2, $3, $4, $5, $6, $7)`, orderID, kind, refID, name, tapNo, price, ml)
	return err
}

// AddOrderItem 点一下加一件；同样的未结商品合并数量，上限 999。
func AddOrderItem(ctx context.Context, pool *pgxpool.Pool, orderID int64, kind string, refID int64, name string, price, ml int) error {
	if price < 0 || ml < 0 {
		return platform.UserErr("单价和容量不能为负")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := lockOpenOrder(ctx, tx, orderID); err != nil {
		return err
	}
	if err := upsertOrderItemTx(ctx, tx, orderID, kind, refID, name, "", price, ml); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AddBeerOrderItem 在同一事务里加购在售桶装啤酒（持有开单锁与 FOR SHARE 桶/酒锁，消除加购与下架竞态）。
func AddBeerOrderItem(ctx context.Context, pool *pgxpool.Pool, orderID, kegID int64, ml int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := lockOpenOrder(ctx, tx, orderID); err != nil {
		return err
	}
	// 先无锁解析 beer_id，再严格按 beers -> kegs 顺序加 FOR SHARE 锁，与库存开/结桶锁序保持一致避免 AB-BA 死锁。
	var beerID int64
	err = tx.QueryRow(ctx, `select beer_id from kegs where id=$1`, kegID).Scan(&beerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("这桶酒不在售")
	}
	if err != nil {
		return err
	}
	var name, tapNo string
	var price int
	var onScreen, archived bool
	err = tx.QueryRow(ctx, `
		select case when btrim(brewery) <> '' then btrim(brewery) || ' · ' || name else name end,
			coalesce(no, ''),
			on_screen,
			archived_at is not null,
			case $2::int when 150 then coalesce(price_150, 0)
				when 330 then coalesce(price_330, 0)
				when 500 then coalesce(price_500, 0)
				else 0 end
		from beers where id=$1 for share`, beerID, ml).Scan(&name, &tapNo, &onScreen, &archived, &price)
	if errors.Is(err, pgx.ErrNoRows) || !onScreen || archived {
		return platform.UserErr("这桶酒不在售")
	}
	if err != nil {
		return err
	}
	var tapped bool
	err = tx.QueryRow(ctx, `select tapped_at is not null and finished_at is null
		from kegs where id=$1 and beer_id=$2 for share`, kegID, beerID).Scan(&tapped)
	if errors.Is(err, pgx.ErrNoRows) || !tapped {
		return platform.UserErr("这桶酒不在售")
	}
	if err != nil {
		return err
	}
	if price <= 0 {
		return platform.UserErr("这桶酒没开这个杯型")
	}
	if err := upsertOrderItemTx(ctx, tx, orderID, "beer", kegID, name, tapNo, price, ml); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AddRetailOrderItem 在同一事务里加购在架零售商品（持有开单锁与 FOR SHARE 商品锁）。
func AddRetailOrderItem(ctx context.Context, pool *pgxpool.Pool, orderID, retailID int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := lockOpenOrder(ctx, tx, orderID); err != nil {
		return err
	}
	var name, spec string
	var price, stock int
	var active, archived bool
	err = tx.QueryRow(ctx, `select name, spec, price_cents, stock, active, archived_at is not null
		from retail_items where id=$1 for share`, retailID).Scan(&name, &spec, &price, &stock, &active, &archived)
	if errors.Is(err, pgx.ErrNoRows) || archived || !active || stock < 1 {
		return platform.UserErr("这件商品不能卖了")
	}
	if err != nil {
		return err
	}
	if spec != "" {
		name += " " + spec
	}
	if err := upsertOrderItemTx(ctx, tx, orderID, "retail", retailID, name, "", price, 0); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func LessOrderItem(ctx context.Context, pool *pgxpool.Pool, orderID, itemID int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	spotKey, err := lockOpenOrder(ctx, tx, orderID)
	if err != nil {
		return err
	}
	ct, err := tx.Exec(ctx, `update order_items set qty = qty - 1
		where id=$1 and order_id=$2 and paid_at is null and qty > 1`, itemID, orderID)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		delCt, err := tx.Exec(ctx, `delete from order_items
			where id=$1 and order_id=$2 and paid_at is null`, itemID, orderID)
		if err != nil {
			return err
		}
		if delCt.RowsAffected() > 0 {
			now := time.Now()
			if activeFF, ffErr := loyalty.LoadOrderActiveFreeFlow(ctx, tx, orderID, true); ffErr != nil {
				return ffErr
			} else if activeFF != nil && activeFF.IsExpiredAt(now) {
				if err := expireFreeFlowTx(ctx, tx, SpotLabel(spotKey), activeFF); err != nil {
					return err
				}
			}
			// 若订单已有结账记录且删完最后一条未付明细，则自动关闭账单避免永远滞留「部分结 · 待付 ¥0」；未到期畅饮单保持开启。
			if _, err := tx.Exec(ctx, `update orders set closed_at = $2
				where id=$1 and closed_at is null
				  and not exists (select 1 from order_items where order_id=$1 and paid_at is null)
				  and not exists (select 1 from order_free_flows where order_id=$1 and status='active' and expires_at > $2)
				  and (exists (select 1 from payments where order_id=$1)
				       or exists (select 1 from order_items where order_id=$1 and paid_at is not null))`, orderID, now); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

func MoreOrderItem(ctx context.Context, pool *pgxpool.Pool, orderID, itemID int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := lockOpenOrder(ctx, tx, orderID); err != nil {
		return err
	}
	var kind string
	var refID int64
	var qty int
	err = tx.QueryRow(ctx, `select kind, ref_id, qty from order_items where id=$1 and order_id=$2 and paid_at is null for update`,
		itemID, orderID).Scan(&kind, &refID, &qty)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	switch kind {
	case "beer":
		var sellable bool
		if err := tx.QueryRow(ctx, `select exists(
			select 1 from kegs k join beers b on b.id = k.beer_id
			where k.id=$1 and b.on_screen and b.archived_at is null and k.tapped_at is not null and k.finished_at is null
		)`, refID).Scan(&sellable); err != nil {
			return err
		}
		if !sellable {
			return platform.UserErr("这桶酒已停售或已换桶，请从右侧菜单重新点单")
		}
	case "retail":
		var sellable bool
		if err := tx.QueryRow(ctx, `select exists(
			select 1 from retail_items
			where id=$1 and archived_at is null and active and stock > $2
		)`, refID, qty).Scan(&sellable); err != nil {
			return err
		}
		if !sellable {
			return platform.UserErr("这件商品已下架或库存不足")
		}
	}
	if qty >= maxOrderLineQty {
		return platform.UserErr(fmt.Sprintf("单行数量最多 %d 份", maxOrderLineQty))
	}
	if _, err := tx.Exec(ctx, `update order_items set qty = qty + 1
		where id=$1 and order_id=$2 and paid_at is null`, itemID, orderID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---------- 结账 ----------

type Payment struct {
	ID                    int64
	OrderID               int64
	Label                 string
	Amount                int
	GrossCents            int
	DiscountCents         int
	FreeFlowDiscountCents int
	PassDiscountCents     int
	MemberDiscountCents   int
	ManualDiscountCents   int
	PointsDiscountCents   int
	BalancePaidCents      int
	ExternalPaidCents     int
	Items                 int
	Method                string
	DiscountLabel         string
	DiscountNote          string
	MemberID              *int64
	MemberName            string
	MemberPhone           string
	MemberBalanceAfter    *int
	PointsSpent           int
	PointsEarned          int
	PassCupsUsed          int
}

func (p Payment) AmountText() string { return platform.PriceText(p.Amount) }
func (p Payment) GrossText() string {
	if p.GrossCents <= 0 && p.Amount > 0 {
		return platform.PriceText(p.Amount)
	}
	return platform.PriceText(p.GrossCents)
}
func (p Payment) DiscountText() string { return platform.PriceText(p.DiscountCents) }
func (p Payment) EffectiveDiscountCents() int {
	return max(0, p.DiscountCents-p.FreeFlowDiscountCents)
}
func (p Payment) EffectiveDiscountText() string {
	return platform.PriceText(p.EffectiveDiscountCents())
}
func (p Payment) HasEffectiveDiscount() bool { return p.EffectiveDiscountCents() > 0 }
func (p Payment) BalancePaidText() string    { return platform.PriceText(p.BalancePaidCents) }
func (p Payment) ExternalPaidText() string   { return platform.PriceText(p.ExternalPaidCents) }
func (p Payment) MemberBalanceText() string {
	if p.MemberBalanceAfter == nil {
		return "—"
	}
	return platform.PriceText(*p.MemberBalanceAfter)
}
func (p Payment) HasDiscount() bool { return p.DiscountCents > 0 || p.DiscountLabel != "" }
func (p Payment) MethodText() string {
	return PayMethodLabel(p.Method)
}

func PayMethodLabel(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "cash":
		return "现金"
	case "card":
		return "刷卡"
	case "balance":
		return "会员储值"
	case "pass":
		return "月卡抵扣"
	case "free_flow":
		return "畅饮记账"
	case "comp":
		return "免单"
	case "other":
		return "其他"
	default:
		return "扫码"
	}
}

type PayOptions struct {
	Method                string
	IdempotencyKey        string
	ExpectedTotalCents    *int
	ExpectedExternalCents *int
	MemberID              *int64 // nil 表示沿用订单默认会员；<=0 表示本次按散客结账
	MemberPassID          *int64
	UsePass               bool
	PassCupsRequested     int
	DiscountRuleID        *int64
	CustomDiscount        *loyalty.CustomDiscount
	DiscountNote          string
	UsePoints             bool
	UseBalance            bool
	ActorRole             string
	LoyaltyCfg            *settings.LoyaltyConfig
}

// PayResult 是结账事务提交后的完整摘要，供小票打印扩展与领域事件广播使用。
type PayResult struct {
	PaymentID             int64
	OrderID               int64
	Spot                  string
	SpotLabel             string
	GrossCents            int
	DiscountCents         int
	AmountCents           int
	FreeFlowDiscountCents int
	FreeFlowCups          int
	FreeFlowID            *int64
	FreeFlowExpiresAt     *time.Time
	PassDiscountCents     int
	PassQuotaSavedCents   int
	MemberDiscountCents   int
	ManualDiscountCents   int
	PointsDiscountCents   int
	BalancePaidCents      int
	ExternalPaidCents     int
	DiscountLabel         string
	MemberID              *int64
	MemberName            string
	MemberPhone           string
	MemberPassID          *int64
	PassCupsUsed          int
	PointsSpent           int
	PointsEarned          int
	ItemsCount            int
	Closed                bool
	Method                string
	SkippedCount          int
	OverSoldCount         int
	Replayed              bool
	Lines                 []ReceiptLine
	LowStock              []inventory.LowStockItem
}

func parseClientPayMethod(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "qr":
		return "qr", nil
	case "cash":
		return "cash", nil
	case "card":
		return "card", nil
	case "other":
		return "other", nil
	case "balance":
		return "balance", nil
	default:
		return "", platform.UserErr("不支持的收款方式")
	}
}

func normalizePayMethod(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "", "qr":
		return "qr"
	case "cash":
		return "cash"
	case "card":
		return "card"
	case "balance":
		return "balance"
	case "pass":
		return "pass"
	case "free_flow":
		return "free_flow"
	case "comp":
		return "comp"
	case "other":
		return "other"
	default:
		return "qr"
	}
}

func validateExternalPayMethod(raw string) (string, error) {
	m, err := parseClientPayMethod(raw)
	if err != nil {
		return "", platform.UserErr("畅饮费用仅支持扫码、现金、刷卡或其他方式收取，暂不支持储值/月卡/免单")
	}
	switch m {
	case "qr", "cash", "card", "other":
		return m, nil
	default:
		return "", platform.UserErr("畅饮费用仅支持扫码、现金、刷卡或其他方式收取，暂不支持储值/月卡/免单")
	}
}

func uniqPositiveIDs(ids []int64) []int64 {
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func effectiveLoyaltyConfig(cfg *settings.LoyaltyConfig) settings.LoyaltyConfig {
	if cfg != nil {
		return cfg.Normalized()
	}
	return settings.DefaultLoyaltyConfig()
}

func findReplayedPaymentTx(ctx context.Context, tx pgx.Tx, orderID int64, spotKey, spotLbl string, closed bool, idemKey string) (PayResult, bool, error) {
	if idemKey == "" {
		return PayResult{}, false, nil
	}
	existing := PayResult{
		OrderID:   orderID,
		Spot:      spotKey,
		SpotLabel: spotLbl,
		Closed:    closed,
		Replayed:  true,
	}
	var memberName, memberPhone *string
	err := tx.QueryRow(ctx, `select p.id, p.amount_cents, coalesce(p.gross_cents, p.amount_cents), p.discount_cents,
		p.free_flow_id, p.free_flow_discount_cents,
		p.pass_discount_cents, p.member_discount_cents, p.manual_discount_cents, p.points_discount_cents,
		p.balance_paid_cents, coalesce(p.external_paid_cents, p.amount_cents), p.discount_label,
		p.member_id, m.name, m.phone, p.member_pass_id, p.points_spent, p.points_earned, p.items_count, p.method,
		coalesce((select sum(qty)::int from order_items where payment_id=p.id and kind='beer' and free_flow_id is not null), 0),
		coalesce((select sum(u.cups)::int from member_pass_usages u where u.payment_id=p.id), 0),
		coalesce((select sum(u.saved_cents)::int from member_pass_usages u where u.payment_id=p.id), 0),
		ff.expires_at
		from payments p
		left join members m on m.id = p.member_id
		left join order_free_flows ff on ff.id = p.free_flow_id
		where p.order_id=$1 and p.idempotency_key=$2`, orderID, idemKey).
		Scan(&existing.PaymentID, &existing.AmountCents, &existing.GrossCents, &existing.DiscountCents,
			&existing.FreeFlowID, &existing.FreeFlowDiscountCents,
			&existing.PassDiscountCents, &existing.MemberDiscountCents, &existing.ManualDiscountCents, &existing.PointsDiscountCents,
			&existing.BalancePaidCents, &existing.ExternalPaidCents, &existing.DiscountLabel,
			&existing.MemberID, &memberName, &memberPhone, &existing.MemberPassID, &existing.PointsSpent, &existing.PointsEarned,
			&existing.ItemsCount, &existing.Method, &existing.FreeFlowCups, &existing.PassCupsUsed, &existing.PassQuotaSavedCents,
			&existing.FreeFlowExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PayResult{}, false, nil
	}
	if err != nil {
		return PayResult{}, false, err
	}
	if memberName != nil {
		existing.MemberName = *memberName
	}
	if memberPhone != nil {
		existing.MemberPhone = *memberPhone
	}
	return existing, true, nil
}

func freeFlowStatsTx(ctx context.Context, tx pgx.Tx, ffID int64) (cups, ml int, grossCents, costCents int64, err error) {
	err = tx.QueryRow(ctx, `
		select coalesce(sum(oi.qty), 0)::int,
		       coalesce(sum(oi.ml * oi.qty), 0)::int,
		       coalesce(sum(oi.unit_cents::bigint * oi.qty::bigint), 0)::bigint,
		       coalesce(sum(round(k.cost_cents::numeric * oi.ml * oi.qty / nullif(k.capacity_ml, 0)))::bigint, 0)::bigint
		from order_items oi
		left join kegs k on oi.kind = 'beer' and k.id = oi.ref_id
		where oi.free_flow_id = $1 and oi.kind = 'beer' and oi.paid_at is not null`, ffID).
		Scan(&cups, &ml, &grossCents, &costCents)
	return
}

func expireFreeFlowTx(ctx context.Context, tx pgx.Tx, spotLbl string, ff *loyalty.FreeFlowSession) error {
	if ff == nil {
		return nil
	}
	cups, ml, grossCents, costCents, err := freeFlowStatsTx(ctx, tx, ff.ID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update order_free_flows set status='ended', ended_at=expires_at where id=$1`, ff.ID); err != nil {
		return err
	}
	detail := fmt.Sprintf("到期自动结束单人畅饮「%s」· 时段 %s → %s · 实收 %s · 累计出酒 %d 杯（%dml · 折合原价 %s · 桶装成本 %s）",
		ff.RuleName, ff.StartedText(), ff.ExpiresText(),
		platform.PriceText(ff.TotalPaidCents), cups, ml,
		platform.PriceText(int(grossCents)), platform.PriceText(int(costCents)))
	return platform.LogOperation(ctx, tx, platform.OpFreeFlowEnd, spotLbl, detail)
}

func resolveCheckoutPricingTx(ctx context.Context, tx pgx.Tx, orderID int64, spotLbl string, orderMemberID *int64, lineInputs []loyalty.OrderLineInput, opts PayOptions, now time.Time, lockForUpdate bool) (loyalty.PricingResult, *loyalty.MemberSnapshot, *loyalty.FreeFlowSession, *loyalty.DiscountRule, error) {
	activeFF, err := loyalty.LoadOrderActiveFreeFlow(ctx, tx, orderID, lockForUpdate)
	if err != nil {
		return loyalty.PricingResult{}, nil, nil, nil, err
	}
	if activeFF != nil && activeFF.IsExpiredAt(now) {
		if lockForUpdate {
			if err := expireFreeFlowTx(ctx, tx, spotLbl, activeFF); err != nil {
				return loyalty.PricingResult{}, nil, nil, nil, err
			}
		}
		activeFF = nil
	}

	var effMemberID int64
	if opts.MemberID != nil {
		if *opts.MemberID > 0 {
			effMemberID = *opts.MemberID
		}
	} else if orderMemberID != nil && *orderMemberID > 0 {
		effMemberID = *orderMemberID
	}

	// 仅在显式勾选使用月卡时校验指定 pass_id；未勾选月卡时不因旧卡已作废/过期而阻塞整笔结账
	var passID int64
	if opts.UsePass && opts.MemberPassID != nil && *opts.MemberPassID > 0 {
		passID = *opts.MemberPassID
	}
	memberSnap, err := loyalty.LoadCheckoutMemberSnapshot(ctx, tx, effMemberID, passID, now, lockForUpdate)
	if err != nil {
		return loyalty.PricingResult{}, nil, nil, nil, err
	}

	var rule *loyalty.DiscountRule
	if opts.DiscountRuleID != nil && *opts.DiscountRuleID > 0 {
		r, rerr := loyalty.GetDiscountRule(ctx, tx, *opts.DiscountRuleID)
		if errors.Is(rerr, pgx.ErrNoRows) {
			return loyalty.PricingResult{}, nil, nil, nil, platform.UserErr("找不到所选的折扣规则")
		}
		if rerr != nil {
			return loyalty.PricingResult{}, nil, nil, nil, rerr
		}
		rule = &r
	}

	var usedRuleIDs map[int64]bool
	urows, uerr := tx.Query(ctx, `select distinct discount_rule_id
		from payments
		where order_id=$1 and discount_rule_id is not null and refunded_at is null`, orderID)
	if uerr != nil {
		return loyalty.PricingResult{}, memberSnap, activeFF, rule, uerr
	}
	for urows.Next() {
		var rid int64
		if serr := urows.Scan(&rid); serr != nil {
			urows.Close()
			return loyalty.PricingResult{}, memberSnap, activeFF, rule, serr
		}
		if usedRuleIDs == nil {
			usedRuleIDs = make(map[int64]bool)
		}
		usedRuleIDs[rid] = true
	}
	urows.Close()
	if uerr := urows.Err(); uerr != nil {
		return loyalty.PricingResult{}, memberSnap, activeFF, rule, uerr
	}

	role := strings.TrimSpace(opts.ActorRole)
	if role == "" {
		role = platform.ActorRole(ctx)
	}

	method, err := parseClientPayMethod(opts.Method)
	if err != nil {
		return loyalty.PricingResult{}, memberSnap, activeFF, rule, err
	}

	res, err := loyalty.CalculateCheckout(loyalty.PricingRequest{
		Lines:             lineInputs,
		Member:            memberSnap,
		ActiveFreeFlow:    activeFF,
		Now:               now,
		UsePass:           opts.UsePass,
		PassCupsRequested: opts.PassCupsRequested,
		Rule:              rule,
		UsedRuleIDs:       usedRuleIDs,
		Custom:            opts.CustomDiscount,
		DiscountNote:      opts.DiscountNote,
		UsePoints:         opts.UsePoints,
		UseBalance:        opts.UseBalance,
		PayMethod:         method,
		ActorRole:         role,
		LoyaltyCfg:        effectiveLoyaltyConfig(opts.LoyaltyCfg),
	})
	if err != nil {
		return loyalty.PricingResult{}, memberSnap, activeFF, rule, err
	}
	return res, memberSnap, activeFF, rule, nil
}

// PreviewCheckout 在只读快照内试算勾选商品的折扣、月卡、积分与储值拆账结果（不锁表不落库）。
func PreviewCheckout(ctx context.Context, pool *pgxpool.Pool, orderID int64, ids []int64, opts PayOptions) (loyalty.PricingResult, *loyalty.MemberSnapshot, error) {
	uniqIDs := uniqPositiveIDs(ids)
	if len(uniqIDs) == 0 {
		return loyalty.PricingResult{}, nil, platform.UserErr("先勾选要结账的商品")
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return loyalty.PricingResult{}, nil, err
	}
	defer tx.Rollback(ctx)

	var closedAt *time.Time
	var orderMemberID *int64
	err = tx.QueryRow(ctx, `select closed_at, member_id from orders where id=$1`, orderID).Scan(&closedAt, &orderMemberID)
	if errors.Is(err, pgx.ErrNoRows) {
		return loyalty.PricingResult{}, nil, platform.UserErr("找不到这张账单")
	}
	if err != nil {
		return loyalty.PricingResult{}, nil, err
	}
	if closedAt != nil {
		return loyalty.PricingResult{}, nil, platform.UserErr("这张单已经结了")
	}

	rows, err := tx.Query(ctx, `select i.id, i.kind, i.name, i.unit_cents, i.qty, i.ml,
		coalesce(nullif(i.tap_no, ''), coalesce(b.no, ''))
		from order_items i
		left join kegs k on i.kind='beer' and k.id=i.ref_id
		left join beers b on b.id=k.beer_id
		where i.order_id=$1 and i.paid_at is null and i.id = any($2::bigint[])
		order by i.id`, orderID, uniqIDs)
	if err != nil {
		return loyalty.PricingResult{}, nil, err
	}
	var lineInputs []loyalty.OrderLineInput
	for rows.Next() {
		var l loyalty.OrderLineInput
		if err := rows.Scan(&l.ItemID, &l.Kind, &l.Name, &l.UnitCents, &l.Qty, &l.ML, &l.TapNo); err != nil {
			rows.Close()
			return loyalty.PricingResult{}, nil, err
		}
		lineInputs = append(lineInputs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return loyalty.PricingResult{}, nil, err
	}
	if len(lineInputs) == 0 {
		return loyalty.PricingResult{}, nil, platform.UserErr("这些商品已经结过账了")
	}

	res, memberSnap, _, _, err := resolveCheckoutPricingTx(ctx, tx, orderID, "", orderMemberID, lineInputs, opts, time.Now(), false)
	if err != nil {
		return loyalty.PricingResult{}, memberSnap, err
	}
	return res, memberSnap, tx.Commit(ctx)
}

func PayItems(ctx context.Context, pool *pgxpool.Pool, orderID int64, ids []int64) (int64, error) {
	res, err := PayItemsWithGateway(ctx, pool, ManualGateway{}, orderID, ids)
	return res.PaymentID, err
}

// PayItemsWithGateway 把勾选的商品结掉：锁住账单，售出、网关确认、支付、标记已结都在同一事务里。
func PayItemsWithGateway(ctx context.Context, pool *pgxpool.Pool, gw PaymentGateway, orderID int64, ids []int64) (PayResult, error) {
	return PayItemsWithOptions(ctx, pool, gw, orderID, ids, PayOptions{})
}

// PayItemsWithOptions 支持幂等键、畅饮记账、会员/月卡/折扣/积分/储值分账、应收金额校验与全局确定性加锁，消除死锁与重复收款。
// 全局行锁顺序：orders -> order_items(ASC) -> order_free_flows -> members -> member_passes -> kegs(ASC) -> retail_items(ASC)。
func PayItemsWithOptions(ctx context.Context, pool *pgxpool.Pool, gw PaymentGateway, orderID int64, ids []int64, opts PayOptions) (PayResult, error) {
	uniqIDs := uniqPositiveIDs(ids)
	if len(uniqIDs) == 0 {
		return PayResult{}, platform.UserErr("先勾选要结账的商品")
	}
	if gw == nil {
		gw = ManualGateway{}
	}
	method, err := parseClientPayMethod(opts.Method)
	if err != nil {
		return PayResult{}, err
	}
	idemKey := loyalty.NormalizeIdempotencyKey(opts.IdempotencyKey)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return PayResult{}, err
	}
	defer tx.Rollback(ctx)

	var spotKey string
	var closedAt *time.Time
	var orderMemberID *int64
	err = tx.QueryRow(ctx, `select spot, closed_at, member_id from orders where id=$1 for update`, orderID).
		Scan(&spotKey, &closedAt, &orderMemberID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PayResult{}, platform.UserErr("找不到这张账单")
	}
	if err != nil {
		return PayResult{}, err
	}
	spotLbl := SpotLabel(spotKey)

	// 封堵 staff 跨会员盗刷：与 PosPreviewPay 对齐，店员显式传 member_id 结账时必须与本单已绑定会员一致
	effectiveRole := platform.ActorRole(ctx)
	if effectiveRole == "" {
		effectiveRole = strings.TrimSpace(opts.ActorRole)
	}
	if effectiveRole == ui.RoleStaff && opts.MemberID != nil && *opts.MemberID > 0 {
		if orderMemberID == nil || *orderMemberID != *opts.MemberID {
			return PayResult{}, platform.UserErr("请先将会员绑定到当前台位后再使用该会员结账")
		}
	}

	if existing, ok, err := findReplayedPaymentTx(ctx, tx, orderID, spotKey, spotLbl, closedAt != nil, idemKey); err != nil {
		return PayResult{}, err
	} else if ok {
		var hasSelectedUnpaid bool
		if uerr := tx.QueryRow(ctx, `select exists(
			select 1 from order_items where order_id=$1 and paid_at is null and id = any($2::bigint[])
		)`, orderID, uniqIDs).Scan(&hasSelectedUnpaid); uerr != nil {
			return PayResult{}, uerr
		}
		if hasSelectedUnpaid {
			return PayResult{}, platform.UserErr("页面状态已过期，请刷新账单后再结账")
		}
		if err := tx.Commit(ctx); err != nil {
			return PayResult{}, err
		}
		return existing, nil
	}
	if closedAt != nil {
		return PayResult{}, platform.UserErr("这张单已经结了")
	}

	rows, err := tx.Query(ctx, `select i.id, i.kind, i.ref_id, i.name, i.unit_cents, i.qty, i.ml, i.added_at,
		coalesce(nullif(i.tap_no, ''), coalesce(b.no, ''))
		from order_items i
		left join kegs k on i.kind='beer' and k.id=i.ref_id
		left join beers b on b.id=k.beer_id
		where i.order_id=$1 and i.paid_at is null and i.id = any($2::bigint[])
		order by i.id
		for update of i`, orderID, uniqIDs)
	if err != nil {
		return PayResult{}, err
	}
	type line struct {
		id, refID         int64
		kind, name, tapNo string
		unit, qty, ml     int
		addedAt           time.Time
	}
	var lines []line
	for rows.Next() {
		var l line
		if err := rows.Scan(&l.id, &l.kind, &l.refID, &l.name, &l.unit, &l.qty, &l.ml, &l.addedAt, &l.tapNo); err != nil {
			rows.Close()
			return PayResult{}, err
		}
		lines = append(lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PayResult{}, err
	}
	if len(lines) == 0 {
		return PayResult{}, platform.UserErr("这些商品已经结过账了")
	}

	var skippedCount int
	if err := tx.QueryRow(ctx, `select count(*)::int from order_items
		where order_id=$1 and paid_at is not null and id = any($2::bigint[])`, orderID, uniqIDs).Scan(&skippedCount); err != nil {
		return PayResult{}, err
	}

	lineInputs := make([]loyalty.OrderLineInput, len(lines))
	for i, l := range lines {
		lineInputs[i] = loyalty.OrderLineInput{
			ItemID:    l.id,
			Kind:      l.kind,
			Name:      l.name,
			TapNo:     l.tapNo,
			UnitCents: l.unit,
			Qty:       l.qty,
			ML:        l.ml,
		}
	}
	now := time.Now()
	pricing, memberSnap, activeFF, rule, err := resolveCheckoutPricingTx(ctx, tx, orderID, spotLbl, orderMemberID, lineInputs, opts, now, true)
	if err != nil {
		return PayResult{}, err
	}
	if opts.ExpectedTotalCents != nil && *opts.ExpectedTotalCents != pricing.AmountCents {
		return PayResult{}, platform.UserErr("账单金额已变动，请刷新核对后再收款")
	}
	if opts.ExpectedExternalCents != nil && *opts.ExpectedExternalCents != pricing.ExternalPaidCents {
		return PayResult{}, platform.UserErr("会员储值扣款或外部补差金额已变动，请刷新核对后再收款")
	}

	// 若 0 元全免或全额由储值付清，统一自动修正支付方式标记（不受前端当前勾选的现金/刷卡/扫码影响）
	if pricing.AmountCents > 0 && pricing.ExternalPaidCents == 0 && pricing.BalancePaidCents > 0 {
		method = "balance"
	} else if pricing.AmountCents == 0 {
		switch {
		case pricing.FreeFlowCups > 0 && pricing.PassCupsUsed == 0 && pricing.ManualDiscountCents == 0 && pricing.PointsDiscountCents == 0:
			method = "free_flow"
		case pricing.PassCupsUsed > 0 && pricing.ManualDiscountCents == 0 && pricing.PointsDiscountCents == 0:
			method = "pass"
		case rule != nil && rule.Kind == "comp":
			method = "comp"
		case pricing.FreeFlowCups > 0:
			method = "free_flow"
		case pricing.PassCupsUsed > 0:
			method = "pass"
		default:
			method = "comp"
		}
	}

	count := 0
	lineIDs := make([]int64, 0, len(lines))
	lineDiscs := make([]int, 0, len(lines))
	linePaids := make([]int, 0, len(lines))
	linePassQtys := make([]int, 0, len(lines))
	lineFreeFlowIDs := make([]int64, 0, len(lines))
	receiptLines := make([]ReceiptLine, 0, len(lines))
	var retail []inventory.SaleLine
	kegLockMap := make(map[int64]bool)
	var kegLockIDs []int64

	for i, l := range lines {
		lp := pricing.Lines[i]
		netCopy := lp.PaidCents
		switch l.kind {
		case "beer":
			if !kegLockMap[l.refID] {
				kegLockMap[l.refID] = true
				kegLockIDs = append(kegLockIDs, l.refID)
			}
		case "retail":
			retail = append(retail, inventory.SaleLine{
				Item:     inventory.RetailItem{ID: l.refID, Name: l.name, PriceCents: l.unit},
				Qty:      l.qty,
				NetCents: &netCopy,
			})
		default:
			return PayResult{}, platform.UserErr("账单里有不认识的商品")
		}
		lineIDs = append(lineIDs, l.id)
		lineDiscs = append(lineDiscs, lp.DiscountCents)
		linePaids = append(linePaids, lp.PaidCents)
		linePassQtys = append(linePassQtys, lp.PassRedeemedQty)
		var ffIDForLine int64
		if lp.FreeFlowCovered && pricing.FreeFlowID != nil {
			ffIDForLine = *pricing.FreeFlowID
		}
		lineFreeFlowIDs = append(lineFreeFlowIDs, ffIDForLine)
		receiptLines = append(receiptLines, ReceiptLine{
			Name:      l.name,
			Kind:      l.kind,
			ML:        l.ml,
			Qty:       l.qty,
			UnitCents: l.unit,
		})
		count += l.qty
	}

	// 按固定顺序先锁所有涉及的酒桶，再按 ID 升序前置锁并校验所有零售 SKU，严格遵守 7 表锁序且在扣库存失败时免调支付网关。
	sort.Slice(kegLockIDs, func(i, j int) bool { return kegLockIDs[i] < kegLockIDs[j] })
	kegSnaps, err := inventory.LockKegsForOrderTx(ctx, tx, kegLockIDs)
	if err != nil {
		return PayResult{}, err
	}

	for i, l := range lines {
		if l.kind == "beer" {
			snap, ok := kegSnaps[l.refID]
			if err := inventory.CheckKegOrderSnap(snap, ok, l.qty, l.ml*l.qty, pricing.Lines[i].PaidCents, l.addedAt); err != nil {
				return PayResult{}, err
			}
		}
	}
	if err := lockAndValidateRetailForOrderTx(ctx, tx, retail); err != nil {
		return PayResult{}, err
	}

	var effMemberPtr *int64
	var memberName, memberPhone string
	if memberSnap != nil {
		idCopy := memberSnap.ID
		effMemberPtr = &idCopy
		memberName = memberSnap.Name
		memberPhone = memberSnap.Phone
	}

	actor := platform.OperationActor(ctx)
	var gwRes PaymentResult
	provider := ""
	if pricing.ExternalPaidCents > 0 {
		gwRes, err = gw.Settle(ctx, PaymentRequest{
			OrderID:           orderID,
			SpotLabel:         spotLbl,
			GrossCents:        pricing.GrossCents,
			DiscountCents:     pricing.DiscountCents,
			AmountCents:       pricing.AmountCents,
			BalancePaidCents:  pricing.BalancePaidCents,
			ExternalPaidCents: pricing.ExternalPaidCents,
			ItemsCount:        count,
			Actor:             actor,
			Method:            method,
			IdempotencyKey:    idemKey,
			MemberID:          effMemberPtr,
			DiscountLabel:     pricing.DiscountLabel,
		})
		if err != nil {
			return PayResult{}, err
		}
		provider = strings.TrimSpace(gwRes.Provider)
		if provider == "" {
			provider = gw.Name()
		}
	}
	var idemPtr *string
	if idemKey != "" {
		idemPtr = &idemKey
	}

	var payID int64
	if err := tx.QueryRow(ctx, `insert into payments
		(order_id, amount_cents, items_count, actor, method, provider, reference, idempotency_key,
		 member_id, gross_cents, discount_cents, free_flow_id, free_flow_discount_cents,
		 pass_discount_cents, member_discount_cents, manual_discount_cents, points_discount_cents,
		 balance_paid_cents, external_paid_cents, discount_rule_id, discount_label, discount_note,
		 member_pass_id, points_spent, points_earned)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)
		returning id`,
		orderID, pricing.AmountCents, count, actor, method, provider, strings.TrimSpace(gwRes.Reference), idemPtr,
		effMemberPtr, pricing.GrossCents, pricing.DiscountCents, pricing.FreeFlowID, pricing.FreeFlowDiscountCents,
		pricing.PassDiscountCents, pricing.MemberDiscountCents, pricing.ManualDiscountCents, pricing.PointsDiscountCents,
		pricing.BalancePaidCents, pricing.ExternalPaidCents, pricing.DiscountRuleID, pricing.DiscountLabel, pricing.DiscountNote,
		pricing.MemberPassID, pricing.PointsSpent, pricing.PointsEarned).Scan(&payID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return PayResult{}, platform.UserErr("这笔支付已提交，请勿重复操作")
		}
		return PayResult{}, err
	}

	overSoldCount := 0
	var ffDescs []string
	var ffBatchML, ffBatchGross int
	var ffBatchCost int64
	for i, l := range lines {
		if l.kind == "beer" {
			snap := kegSnaps[l.refID]
			lp := pricing.Lines[i]
			over, err := inventory.AddPourForOrderWithPromoTx(
				ctx, tx, l.refID, l.qty, l.ml*l.qty,
				lp.PaidCents, lp.GrossCents, beerLinePromoKind(lp), &payID, &snap,
			)
			if err != nil {
				return PayResult{}, err
			}
			if over {
				overSoldCount++
			}
			if lp.FreeFlowCovered {
				mlTotal := l.ml * l.qty
				gross := l.unit * l.qty
				ffBatchML += mlTotal
				ffBatchGross += gross
				if snap.CostCents > 0 && snap.CapacityML > 0 {
					ffBatchCost += (int64(snap.CostCents)*int64(mlTotal) + int64(snap.CapacityML)/2) / int64(snap.CapacityML)
				}
				ffDescs = append(ffDescs, fmt.Sprintf("%s %dml×%d(%s)", l.name, l.ml, l.qty, platform.PriceText(gross)))
			}
		}
	}

	var lowStock []inventory.LowStockItem
	if len(retail) > 0 {
		_, lowStock, err = inventory.SellRetailWithPaymentTx(ctx, tx, retail, &payID)
		if err != nil {
			return PayResult{}, err
		}
	}

	applyRes, err := loyalty.ApplyCheckoutWithResultTx(ctx, tx, loyalty.CheckoutApplyRequest{
		OrderID:   orderID,
		PaymentID: payID,
		SpotLabel: spotLbl,
		Member:    memberSnap,
		Pricing:   pricing,
		Now:       now,
	})
	if err != nil {
		return PayResult{}, err
	}
	actualPointsEarned := pricing.PointsEarned
	if memberSnap != nil && applyRes.PointsEarned != pricing.PointsEarned {
		actualPointsEarned = applyRes.PointsEarned
		if _, err := tx.Exec(ctx, `update payments set points_earned=$2 where id=$1`, payID, actualPointsEarned); err != nil {
			return PayResult{}, err
		}
	}

	if _, err := tx.Exec(ctx, `update order_items oi
		set paid_at = now(), payment_id = $2,
		    discount_cents = v.disc, paid_cents = v.paid, pass_redeemed_qty = v.pass_qty,
		    free_flow_id = nullif(v.ff_id, 0)
		from unnest($3::bigint[], $4::int[], $5::int[], $6::int[], $7::bigint[]) as v(id, disc, paid, pass_qty, ff_id)
		where oi.id = v.id and oi.order_id = $1 and oi.paid_at is null`,
		orderID, payID, lineIDs, lineDiscs, linePaids, linePassQtys, lineFreeFlowIDs); err != nil {
		return PayResult{}, err
	}

	if pricing.FreeFlowCups > 0 && activeFF != nil {
		totCups, totML, _, totCost, serr := freeFlowStatsTx(ctx, tx, activeFF.ID)
		if serr != nil {
			return PayResult{}, serr
		}
		subj := spotLbl
		if memberSnap != nil {
			subj += " · " + memberSnap.Name
		}
		detail := fmt.Sprintf("「%s」出酒 %d 杯（%dml · 折合原价 %s · 桶装成本 %s）：%s；累计 %d 杯 / %dml（%s）",
			activeFF.RuleName, pricing.FreeFlowCups, ffBatchML,
			platform.PriceText(ffBatchGross), platform.PriceText(int(ffBatchCost)),
			strings.Join(ffDescs, "、"), totCups, totML, platform.PriceText(int(totCost)))
		if err := platform.LogOperation(ctx, tx, platform.OpFreeFlowPour, subj, detail); err != nil {
			return PayResult{}, err
		}
	}

	ct, err := tx.Exec(ctx, `update orders set closed_at = $2
		where id=$1
		  and not exists (select 1 from order_items where order_id=$1 and paid_at is null)
		  and not exists (select 1 from order_free_flows where order_id=$1 and status = 'active' and expires_at > $2)`, orderID, now)
	if err != nil {
		return PayResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PayResult{}, err
	}
	return PayResult{
		PaymentID:             payID,
		OrderID:               orderID,
		Spot:                  spotKey,
		SpotLabel:             spotLbl,
		GrossCents:            pricing.GrossCents,
		DiscountCents:         pricing.DiscountCents,
		AmountCents:           pricing.AmountCents,
		FreeFlowDiscountCents: pricing.FreeFlowDiscountCents,
		FreeFlowCups:          pricing.FreeFlowCups,
		FreeFlowID:            pricing.FreeFlowID,
		PassDiscountCents:     pricing.PassDiscountCents,
		PassQuotaSavedCents:   pricing.PassQuotaSavedCents,
		MemberDiscountCents:   pricing.MemberDiscountCents,
		ManualDiscountCents:   pricing.ManualDiscountCents,
		PointsDiscountCents:   pricing.PointsDiscountCents,
		BalancePaidCents:      pricing.BalancePaidCents,
		ExternalPaidCents:     pricing.ExternalPaidCents,
		DiscountLabel:         pricing.DiscountLabel,
		MemberID:              effMemberPtr,
		MemberName:            memberName,
		MemberPhone:           memberPhone,
		MemberPassID:          pricing.MemberPassID,
		PassCupsUsed:          pricing.PassCupsUsed,
		PointsSpent:           pricing.PointsSpent,
		PointsEarned:          actualPointsEarned,
		ItemsCount:            count,
		Closed:                ct.RowsAffected() > 0,
		Method:                method,
		SkippedCount:          skippedCount,
		OverSoldCount:         overSoldCount,
		Lines:                 receiptLines,
		LowStock:              lowStock,
	}, nil
}

func beerLinePromoKind(lp loyalty.LinePricing) string {
	switch {
	case lp.FreeFlowCovered || lp.FreeFlowDiscCents > 0:
		return "free_flow"
	case lp.PassRedeemedQty > 0:
		return "pass"
	case lp.DiscountCents > 0:
		return "discount"
	default:
		return ""
	}
}

// lockAndValidateRetailForOrderTx 按 retail_items.id ASC FOR UPDATE 前置锁定并校验库存与上架状态，
// 保证 7 表全局锁序并在库存不足时早于支付网关调用失败。
func lockAndValidateRetailForOrderTx(ctx context.Context, tx pgx.Tx, lines []inventory.SaleLine) error {
	if len(lines) == 0 {
		return nil
	}
	needQty := make(map[int64]int, len(lines))
	reqName := make(map[int64]string, len(lines))
	ids := make([]int64, 0, len(lines))
	for _, l := range lines {
		if l.Qty <= 0 {
			return platform.UserErr("数量要大于 0")
		}
		if l.Item.PriceCents < 0 {
			return platform.UserErr("售价不能为负")
		}
		if _, seen := needQty[l.Item.ID]; !seen {
			ids = append(ids, l.Item.ID)
			reqName[l.Item.ID] = l.Item.Name
		}
		if int64(needQty[l.Item.ID])+int64(l.Qty) > math.MaxInt32 {
			return platform.UserErr("零售商品数量超出上限")
		}
		needQty[l.Item.ID] += l.Qty
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	found := make(map[int64]bool, len(ids))
	rows, err := tx.Query(ctx, `select id, name, cost_cents, stock, archived_at is not null
		from retail_items where id = any($1::bigint[]) order by id for update`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var name string
		var cost, stock int
		var archived bool
		if err := rows.Scan(&id, &name, &cost, &stock, &archived); err != nil {
			rows.Close()
			return err
		}
		if archived {
			rows.Close()
			return platform.UserErr("「" + name + "」已停用删除，不能售出")
		}
		if cost < 0 {
			rows.Close()
			return platform.UserErr("「" + name + "」成本不能为负")
		}
		if stock < needQty[id] {
			rows.Close()
			return platform.UserErr("「" + reqName[id] + "」库存不够了")
		}
		found[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if !found[id] {
			return platform.UserErr("「" + reqName[id] + "」不存在")
		}
	}
	return nil
}

type freeFlowChargeParams struct {
	orderID        int64
	spotKey        string
	spotLbl        string
	ffID           int64
	ruleID         *int64
	itemName       string
	unitPriceCents int
	count          int
	feeCents       int
	method         string
	discountLabel  string
	note           string
	idemKey        string
	memberID       *int64
	memberName     string
	memberPhone    string
	pointsEarned   int
	gw             PaymentGateway
}

func settleAndInsertFreeFlowChargeTx(ctx context.Context, tx pgx.Tx, p freeFlowChargeParams) (PayResult, error) {
	actor := platform.OperationActor(ctx)
	var gwRes PaymentResult
	var err error
	provider := ""
	if p.feeCents > 0 {
		gwRes, err = p.gw.Settle(ctx, PaymentRequest{
			OrderID:           p.orderID,
			SpotLabel:         p.spotLbl,
			GrossCents:        p.feeCents,
			AmountCents:       p.feeCents,
			ExternalPaidCents: p.feeCents,
			ItemsCount:        p.count,
			Actor:             actor,
			Method:            p.method,
			IdempotencyKey:    p.idemKey,
			MemberID:          p.memberID,
			DiscountLabel:     p.discountLabel,
		})
		if err != nil {
			return PayResult{}, err
		}
		provider = strings.TrimSpace(gwRes.Provider)
		if provider == "" {
			provider = p.gw.Name()
		}
	}
	var idemPtr *string
	if p.idemKey != "" {
		idemPtr = &p.idemKey
	}

	var payID int64
	if err := tx.QueryRow(ctx, `insert into payments
		(order_id, amount_cents, items_count, actor, method, provider, reference, idempotency_key,
		 member_id, gross_cents, external_paid_cents, discount_rule_id, discount_label, discount_note,
		 free_flow_id, points_earned)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		returning id`,
		p.orderID, p.feeCents, p.count, actor, p.method, provider, strings.TrimSpace(gwRes.Reference), idemPtr,
		p.memberID, p.feeCents, p.feeCents, p.ruleID, p.discountLabel, p.note, p.ffID, p.pointsEarned).Scan(&payID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return PayResult{}, platform.UserErr("这笔畅饮收款已提交，请勿重复操作")
		}
		return PayResult{}, err
	}

	if _, err := tx.Exec(ctx, `insert into order_items
		(order_id, kind, ref_id, name, unit_cents, ml, qty, paid_at, payment_id, paid_cents, free_flow_id)
		values ($1, 'free_flow', $2, $3, $4, 0, $5, now(), $6, $7, $2)`,
		p.orderID, p.ffID, p.itemName, p.unitPriceCents, p.count, payID, p.feeCents); err != nil {
		return PayResult{}, err
	}

	ffIDCopy := p.ffID
	return PayResult{
		PaymentID:         payID,
		OrderID:           p.orderID,
		Spot:              p.spotKey,
		SpotLabel:         p.spotLbl,
		GrossCents:        p.feeCents,
		AmountCents:       p.feeCents,
		ExternalPaidCents: p.feeCents,
		FreeFlowID:        &ffIDCopy,
		DiscountLabel:     p.discountLabel,
		MemberID:          p.memberID,
		MemberName:        p.memberName,
		MemberPhone:       p.memberPhone,
		PointsEarned:      p.pointsEarned,
		ItemsCount:        p.count,
		Closed:            false,
		Method:            p.method,
		Lines: []ReceiptLine{{
			Name:      p.itemName,
			Kind:      "free_flow",
			Qty:       p.count,
			UnitCents: p.unitPriceCents,
		}},
	}, nil
}

// FreeFlowStartOptions 描述单人畅饮开通的参数（支持会员购券消费与积分）。
type FreeFlowStartOptions struct {
	Method         string
	Note           string
	IdempotencyKey string
	ActorRole      string
	LoyaltyCfg     *settings.LoyaltyConfig
}

// StartOrderFreeFlow 为未结台位先收费开通单人畅饮活动（当日营业日至次日 07:00 有效；允许先喝后转畅饮，绑会员时计入消费与积分）。
func StartOrderFreeFlow(ctx context.Context, pool *pgxpool.Pool, gw PaymentGateway, orderID, ruleID int64, opts FreeFlowStartOptions) (PayResult, error) {
	if ruleID <= 0 {
		return PayResult{}, platform.UserErr("先选择一个畅饮活动")
	}
	payMethod, err := validateExternalPayMethod(opts.Method)
	if err != nil {
		return PayResult{}, err
	}
	note := strings.TrimSpace(opts.Note)
	if len([]rune(note)) > 200 {
		return PayResult{}, platform.UserErr("备注过长（最多 200 字）")
	}
	idemKey := loyalty.NormalizeIdempotencyKey(opts.IdempotencyKey)
	if gw == nil {
		gw = ManualGateway{}
	}
	role := strings.TrimSpace(opts.ActorRole)
	if role == "" {
		role = platform.ActorRole(ctx)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return PayResult{}, err
	}
	defer tx.Rollback(ctx)

	var spotKey string
	var closedAt *time.Time
	var orderMemberID *int64
	err = tx.QueryRow(ctx, `select spot, closed_at, member_id from orders where id=$1 for update`, orderID).Scan(&spotKey, &closedAt, &orderMemberID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PayResult{}, platform.UserErr("找不到这张账单")
	}
	if err != nil {
		return PayResult{}, err
	}
	spotLbl := SpotLabel(spotKey)

	if existing, ok, err := findReplayedPaymentTx(ctx, tx, orderID, spotKey, spotLbl, closedAt != nil, idemKey); err != nil {
		return PayResult{}, err
	} else if ok {
		var isFFStart bool
		if ferr := tx.QueryRow(ctx, `select exists(select 1 from order_items where payment_id=$1 and kind='free_flow')`, existing.PaymentID).Scan(&isFFStart); ferr != nil {
			return PayResult{}, ferr
		}
		if !isFFStart {
			return PayResult{}, platform.UserErr("页面状态已过期，请刷新账单后再开通畅饮")
		}
		if err := tx.Commit(ctx); err != nil {
			return PayResult{}, err
		}
		return existing, nil
	}
	if closedAt != nil {
		return PayResult{}, platform.UserErr("这张单已经结清，不能再开通畅饮")
	}

	now := time.Now()
	existingFF, err := loyalty.LoadOrderActiveFreeFlow(ctx, tx, orderID, true)
	if err != nil {
		return PayResult{}, err
	}
	if existingFF != nil {
		if existingFF.IsExpiredAt(now) {
			return PayResult{}, platform.UserErr("该台位已有到期的旧畅饮账单，请先结清旧单并重新开台后再开通新畅饮")
		}
		return PayResult{}, platform.UserErr("当前台位已有生效中的单人畅饮活动")
	}
	var hasExpiredFF bool
	if err := tx.QueryRow(ctx, `select exists(
		select 1 from order_free_flows ff
		where ff.order_id = $1
		  and (ff.expires_at <= $2 or ff.status = 'ended')
		  and not exists (
			  select 1 from payments p
			  join order_items oi on oi.payment_id = p.id and oi.kind = 'free_flow'
			  where p.free_flow_id = ff.id and p.refunded_at is not null
		  )
	)`, orderID, now).Scan(&hasExpiredFF); err != nil {
		return PayResult{}, err
	}
	if hasExpiredFF {
		return PayResult{}, platform.UserErr("该台位已有到期的旧畅饮账单，请先结清旧单并重新开台后再开通新畅饮")
	}

	rule, err := loyalty.GetDiscountRule(ctx, tx, ruleID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PayResult{}, platform.UserErr("找不到所选的畅饮方案")
	}
	if err != nil {
		return PayResult{}, err
	}
	if !rule.Active || rule.Kind != "free_flow" || rule.FixedCents <= 0 {
		return PayResult{}, platform.UserErr("所选方案不是有效畅饮活动")
	}
	if !rule.AllowStaff && !loyalty.CanCustomDiscount(role) {
		return PayResult{}, platform.UserErr("当前账号无权开通「" + rule.Name + "」，请联系店长或 BOSS")
	}

	var preBeerCups, preBeerGross int
	if err := tx.QueryRow(ctx, `select coalesce(sum(qty), 0)::int,
		coalesce(sum(unit_cents::bigint * qty::bigint), 0)::bigint
		from order_items where order_id=$1 and paid_at is null and kind='beer'`, orderID).
		Scan(&preBeerCups, &preBeerGross); err != nil {
		return PayResult{}, err
	}

	var memberSnap *loyalty.MemberSnapshot
	var memberPtr *int64
	var memberName, memberPhone string
	var pointsEarned int
	feeCents := rule.FixedCents
	if orderMemberID != nil && *orderMemberID > 0 {
		snap, merr := loyalty.LoadCheckoutMemberSnapshotOpts(ctx, tx, *orderMemberID, now, loyalty.MemberSnapshotOptions{
			LockForUpdate: true,
			SkipPass:      true,
		})
		if merr != nil {
			return PayResult{}, merr
		}
		if !snap.Active {
			return PayResult{}, platform.UserErr("订单绑定的会员已停用，请先点「散客」解绑后再开通畅饮")
		}
		memberSnap = snap
		idCopy := snap.ID
		memberPtr = &idCopy
		memberName = snap.Name
		memberPhone = snap.Phone
		pointsEarned = loyalty.ComputeEarnedPoints(feeCents, snap, effectiveLoyaltyConfig(opts.LoyaltyCfg))
	}

	expiresAt := platform.BusinessDayStart(now).AddDate(0, 0, 1)
	actor := platform.OperationActor(ctx)
	var ffID int64
	if err := tx.QueryRow(ctx, `insert into order_free_flows
		(order_id, discount_rule_id, rule_name, unit_price_cents, headcount, total_paid_cents,
		 allowed_taps, max_unit_cents, status, started_at, expires_at, actor, note)
		values ($1,$2,$3,$4,1,$5,$6,$7,'active',$8,$9,$10,$11)
		returning id`,
		orderID, rule.ID, rule.Name, rule.FixedCents, feeCents,
		rule.AllowedTaps, rule.MaxUnitCents, now, expiresAt, actor, note).Scan(&ffID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return PayResult{}, platform.UserErr("当前台位已有生效中的单人畅饮活动")
		}
		return PayResult{}, err
	}

	res, err := settleAndInsertFreeFlowChargeTx(ctx, tx, freeFlowChargeParams{
		orderID:        orderID,
		spotKey:        spotKey,
		spotLbl:        spotLbl,
		ffID:           ffID,
		ruleID:         &rule.ID,
		itemName:       rule.Name,
		unitPriceCents: rule.FixedCents,
		count:          1,
		feeCents:       feeCents,
		method:         payMethod,
		discountLabel:  fmt.Sprintf("单人畅饮 · %s", rule.Name),
		note:           note,
		idemKey:        idemKey,
		memberID:       memberPtr,
		memberName:     memberName,
		memberPhone:    memberPhone,
		pointsEarned:   pointsEarned,
		gw:             gw,
	})
	if err != nil {
		return PayResult{}, err
	}

	if memberSnap != nil {
		if err := loyalty.ApplyFreeFlowPurchaseTx(ctx, tx, loyalty.FreeFlowPurchaseApplyRequest{
			PaymentID:    res.PaymentID,
			SpotLabel:    spotLbl,
			RuleName:     rule.Name,
			Member:       memberSnap,
			FeeCents:     feeCents,
			PointsEarned: pointsEarned,
		}); err != nil {
			return PayResult{}, err
		}
	}

	detail := fmt.Sprintf("开通单人畅饮「%s」· 实收 %s (%s · %s) · 当日有效至 %s",
		rule.Name, platform.PriceText(feeCents), PayMethodLabel(payMethod),
		rule.FreeFlowRestrictionText(), platform.DateTimeText(&expiresAt))
	if preBeerCups > 0 {
		detail += fmt.Sprintf(" · 含开通前未结啤酒 %d 杯(原价 %s)先喝后转畅饮", preBeerCups, platform.PriceText(preBeerGross))
	}
	if memberSnap != nil {
		detail += fmt.Sprintf(" · 会员 %s 累计消费 +%s/+%d分", memberSnap.Name, platform.PriceText(feeCents), pointsEarned)
	}
	if note != "" {
		detail += " · " + note
	}
	if err := platform.LogOperation(ctx, tx, platform.OpFreeFlowStart, spotLbl, detail); err != nil {
		return PayResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PayResult{}, err
	}
	expCopy := expiresAt
	res.FreeFlowExpiresAt = &expCopy
	return res, nil
}

// QuickSetupMemberRequest 描述 POS 快捷建档/开卡的原子化单事务参数。
type QuickSetupMemberRequest struct {
	Name           string
	Phone          string
	PayCents       int
	BonusCents     int
	RechargeMethod string
	PassPlanID     int64
	PassMethod     string
	OrderID        int64
	IdempotencyKey string
}

// QuickSetupMemberResult 返回原子建档开卡后的会员快照及已落账的充值/购卡结果（供事务提交后发事件）。
type QuickSetupMemberResult struct {
	Member   *loyalty.MemberSnapshot
	Recharge *loyalty.RechargeResult
	Pass     *loyalty.IssuePassResult
	Replayed bool
}

// QuickSetupMember 在单个数据库事务中完成 POS 快捷建档 + 可选充值 + 可选办月卡 + 可选绑定台位，
// 严格遵守 orders -> members -> member_passes 锁序，任意步骤失败整事务回滚；携带幂等键重试命中已注册手机号时核验同幂等键流水并安全重放。
func QuickSetupMember(ctx context.Context, pool *pgxpool.Pool, req QuickSetupMemberRequest) (QuickSetupMemberResult, error) {
	if req.PayCents == 0 && req.BonusCents > 0 {
		return QuickSetupMemberResult{}, platform.UserErr("填写赠金时必须同时填写大于 0 的充值实收金额")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return QuickSetupMemberResult{}, err
	}
	defer tx.Rollback(ctx)

	if req.OrderID > 0 {
		var closedAt *time.Time
		if err := tx.QueryRow(ctx, `select closed_at from orders where id=$1 for update`, req.OrderID).Scan(&closedAt); errors.Is(err, pgx.ErrNoRows) {
			return QuickSetupMemberResult{}, platform.UserErr("找不到要绑定的账单")
		} else if err != nil {
			return QuickSetupMemberResult{}, err
		} else if closedAt != nil {
			return QuickSetupMemberResult{}, platform.UserErr("这张账单已经结清，不能绑定会员")
		}
	}

	idem := loyalty.NormalizeIdempotencyKey(req.IdempotencyKey)
	rIdem := ""
	pIdem := ""
	if idem != "" {
		rIdem = loyalty.NormalizeIdempotencyKey(idem + ":recharge")
		pIdem = loyalty.NormalizeIdempotencyKey(idem + ":pass")
	}

	var memberID int64
	if idem != "" {
		// 使用 SAVEPOINT 包裹 SaveMemberTx，防止手机号唯一冲突 (23505) 中止外层事务，便于安全重放校验。
		sp, spErr := tx.Begin(ctx)
		if spErr != nil {
			return QuickSetupMemberResult{}, spErr
		}
		memberID, err = loyalty.SaveMemberTx(ctx, sp, loyalty.Member{
			Name:   req.Name,
			Phone:  req.Phone,
			Active: true,
		})
		if err == nil {
			if cerr := sp.Commit(ctx); cerr != nil {
				return QuickSetupMemberResult{}, cerr
			}
		} else {
			_ = sp.Rollback(ctx)
			if msg, ok := platform.UserErrorMessage(err); ok && strings.Contains(msg, "手机号已注册") {
				normPhone := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(req.Phone), " ", ""), "-", "")
				replayed, matched, rerr := replayQuickSetupMemberTx(ctx, tx, normPhone, rIdem, pIdem, req)
				if rerr != nil {
					return QuickSetupMemberResult{}, rerr
				}
				if matched {
					if cerr := tx.Commit(ctx); cerr != nil {
						return QuickSetupMemberResult{}, cerr
					}
					return replayed, nil
				}
			}
			return QuickSetupMemberResult{}, err
		}
	} else {
		memberID, err = loyalty.SaveMemberTx(ctx, tx, loyalty.Member{
			Name:   req.Name,
			Phone:  req.Phone,
			Active: true,
		})
		if err != nil {
			return QuickSetupMemberResult{}, err
		}
	}

	var out QuickSetupMemberResult
	if req.PayCents > 0 {
		rec, err := loyalty.RechargeMemberTx(ctx, tx, memberID, req.PayCents, req.BonusCents, req.RechargeMethod, "POS快捷开户充值", rIdem)
		if err != nil {
			return QuickSetupMemberResult{}, err
		}
		out.Recharge = &rec
	}

	if req.PassPlanID > 0 {
		passRes, err := loyalty.IssuePassTx(ctx, tx, memberID, req.PassPlanID, req.PassMethod, "POS快捷办卡", pIdem)
		if err != nil {
			return QuickSetupMemberResult{}, err
		}
		out.Pass = &passRes
	}

	if req.OrderID > 0 {
		if _, err := tx.Exec(ctx, `update orders set member_id=$2 where id=$1`, req.OrderID, memberID); err != nil {
			return QuickSetupMemberResult{}, err
		}
	}

	snap, err := loyalty.LoadCheckoutMemberSnapshot(ctx, tx, memberID, 0, time.Now(), false)
	if err != nil {
		return QuickSetupMemberResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return QuickSetupMemberResult{}, err
	}
	out.Member = snap
	return out, nil
}

func replayQuickSetupMemberTx(ctx context.Context, tx pgx.Tx, normPhone, rIdem, pIdem string, req QuickSetupMemberRequest) (QuickSetupMemberResult, bool, error) {
	var existID int64
	err := tx.QueryRow(ctx, `select id from members where btrim(phone)=$1 for update`, normPhone).Scan(&existID)
	if errors.Is(err, pgx.ErrNoRows) {
		return QuickSetupMemberResult{}, false, nil
	}
	if err != nil {
		return QuickSetupMemberResult{}, false, err
	}

	var hasRecharge, hasPass bool
	if rIdem != "" {
		if err := tx.QueryRow(ctx, `select exists(
			select 1 from member_balance_txns
			where member_id=$1 and kind='recharge' and idempotency_key=$2
		)`, existID, rIdem).Scan(&hasRecharge); err != nil {
			return QuickSetupMemberResult{}, false, err
		}
	}
	if pIdem != "" {
		if err := tx.QueryRow(ctx, `select exists(
			select 1 from member_passes
			where member_id=$1 and idempotency_key=$2
		)`, existID, pIdem).Scan(&hasPass); err != nil {
			return QuickSetupMemberResult{}, false, err
		}
	}
	if !hasRecharge && !hasPass {
		return QuickSetupMemberResult{}, false, nil
	}

	out := QuickSetupMemberResult{Replayed: true}
	if hasRecharge && req.PayCents > 0 {
		rec, err := loyalty.RechargeMemberTx(ctx, tx, existID, req.PayCents, req.BonusCents, req.RechargeMethod, "POS快捷开户充值", rIdem)
		if err != nil {
			return QuickSetupMemberResult{}, false, err
		}
		out.Recharge = &rec
	}
	if hasPass && req.PassPlanID > 0 {
		passRes, err := loyalty.IssuePassTx(ctx, tx, existID, req.PassPlanID, req.PassMethod, "POS快捷办卡", pIdem)
		if err != nil {
			return QuickSetupMemberResult{}, false, err
		}
		out.Pass = &passRes
	}
	snap, err := loyalty.LoadCheckoutMemberSnapshot(ctx, tx, existID, 0, time.Now(), false)
	if err != nil {
		return QuickSetupMemberResult{}, false, err
	}
	out.Member = snap
	return out, true, nil
}

// EndOrderFreeFlow 结束台位畅饮活动并清台关单；若篮子里仍有未记账/未结账明细，则拦截提醒先处理。
func EndOrderFreeFlow(ctx context.Context, pool *pgxpool.Pool, orderID int64) (loyalty.FreeFlowSession, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	defer tx.Rollback(ctx)

	var spotKey string
	var closedAt *time.Time
	err = tx.QueryRow(ctx, `select spot, closed_at from orders where id=$1 for update`, orderID).Scan(&spotKey, &closedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return loyalty.FreeFlowSession{}, platform.UserErr("找不到这张账单")
	}
	if err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	if closedAt != nil {
		return loyalty.FreeFlowSession{}, platform.UserErr("这张单已经结清")
	}

	ff, err := loyalty.LoadOrderActiveFreeFlow(ctx, tx, orderID, true)
	if err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	if ff == nil {
		return loyalty.FreeFlowSession{}, platform.UserErr("当前台位没有进行中的畅饮活动")
	}

	var unpaidCnt int
	if err := tx.QueryRow(ctx, `select count(*)::int from order_items where order_id=$1 and paid_at is null`, orderID).Scan(&unpaidCnt); err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	if unpaidCnt > 0 {
		return loyalty.FreeFlowSession{}, platform.UserErr("篮子里还有未记账或未结账商品，请先点击底部「记账/结账所选」处理后再结束畅饮")
	}

	cups, ml, grossCents, costCents, err := freeFlowStatsTx(ctx, tx, ff.ID)
	if err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	now := time.Now()
	endedAt := now
	if ff.IsExpiredAt(now) {
		endedAt = ff.ExpiresAt
	}
	if _, err := tx.Exec(ctx, `update order_free_flows set status='ended', ended_at=$2 where id=$1`, ff.ID, endedAt); err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	if _, err := tx.Exec(ctx, `update orders set closed_at=$2 where id=$1 and closed_at is null`, orderID, now); err != nil {
		return loyalty.FreeFlowSession{}, err
	}

	spotLbl := SpotLabel(spotKey)
	prefix := "结束单人畅饮"
	if ff.IsExpiredAt(now) {
		prefix = "到期结束单人畅饮"
	}
	detail := fmt.Sprintf("%s「%s」· 时段 %s → %s（截止 %s）· 实收 %s · 累计出酒 %d 杯（%dml · 折合原价 %s · 桶装成本 %s）· 已清台",
		prefix, ff.RuleName, ff.StartedText(), platform.DateTimeText(&endedAt), ff.ExpiresText(),
		platform.PriceText(ff.TotalPaidCents), cups, ml,
		platform.PriceText(int(grossCents)), platform.PriceText(int(costCents)))
	if err := platform.LogOperation(ctx, tx, platform.OpFreeFlowEnd, spotLbl, detail); err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return loyalty.FreeFlowSession{}, err
	}
	ff.Status = "ended"
	ff.EndedAt = &endedAt
	ff.RecordedCups = cups
	ff.RecordedML = ml
	return *ff, nil
}

func LoadPayment(ctx context.Context, pool *pgxpool.Pool, id int64) (Payment, error) {
	var p Payment
	var spotKey string
	var memberName, memberPhone *string
	err := pool.QueryRow(ctx, `select p.id, p.order_id, p.amount_cents,
		coalesce(p.gross_cents, p.amount_cents), p.discount_cents, p.free_flow_discount_cents,
		p.pass_discount_cents, p.member_discount_cents, p.manual_discount_cents, p.points_discount_cents,
		p.balance_paid_cents, coalesce(p.external_paid_cents, p.amount_cents),
		p.items_count, p.method, p.discount_label, p.discount_note,
		p.member_id, m.name, m.phone, m.balance_cents,
		p.points_spent, p.points_earned,
		coalesce((select sum(u.cups)::int from member_pass_usages u where u.payment_id = p.id), 0),
		o.spot
		from payments p
		join orders o on o.id = p.order_id
		left join members m on m.id = p.member_id
		where p.id=$1`, id).
		Scan(&p.ID, &p.OrderID, &p.Amount, &p.GrossCents, &p.DiscountCents, &p.FreeFlowDiscountCents,
			&p.PassDiscountCents, &p.MemberDiscountCents, &p.ManualDiscountCents, &p.PointsDiscountCents,
			&p.BalancePaidCents, &p.ExternalPaidCents,
			&p.Items, &p.Method, &p.DiscountLabel, &p.DiscountNote,
			&p.MemberID, &memberName, &memberPhone, &p.MemberBalanceAfter,
			&p.PointsSpent, &p.PointsEarned, &p.PassCupsUsed, &spotKey)
	p.Label = SpotLabel(spotKey)
	if memberName != nil {
		p.MemberName = *memberName
	}
	if memberPhone != nil {
		p.MemberPhone = *memberPhone
	}
	return p, err
}

// ---------- 菜单 ----------

type PosBeer struct {
	KegID    int64 // 0 表示这桶酒不在售，位置留着但不可点
	No       string
	Brewery  string
	Name     string
	Style    string
	Price150 int
	Price330 int
	Price500 int
}

func (p PosBeer) Sold() bool    { return p.KegID > 0 }
func (p PosBeer) Label() string { return p.Brewery + " · " + p.Name }
func (p PosBeer) CoversFreeFlow(ff *loyalty.FreeFlowSession, unitCents int) bool {
	return ff != nil && ff.CoversBeer(p.No, unitCents)
}
func (p PosBeer) Cups() []catalog.Cup {
	return catalog.Beer{Price150: p.Price150, Price330: p.Price330, Price500: p.Price500}.Cups()
}

func ListPosBeers(ctx context.Context, pool *pgxpool.Pool) ([]PosBeer, error) {
	rows, err := pool.Query(ctx, `
		select coalesce(k.id, 0), b.no, b.brewery, b.name, b.style,
			coalesce(b.price_150, 0), coalesce(b.price_330, 0), coalesce(b.price_500, 0)
		from beers b
		left join kegs k on k.beer_id = b.id
			and k.tapped_at is not null and k.finished_at is null
		where b.on_screen and b.archived_at is null and b.no <> ''
		order by (b.no ~ '^[0-9]{1,18}$') desc,
		         case when b.no ~ '^[0-9]{1,18}$' then b.no::bigint else 0 end asc,
		         b.no asc,
		         b.name asc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PosBeer
	for rows.Next() {
		var p PosBeer
		if err := rows.Scan(&p.KegID, &p.No, &p.Brewery, &p.Name, &p.Style,
			&p.Price150, &p.Price330, &p.Price500); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPosItems 只列能卖的：上架且有库存且未归档。
func ListPosItems(ctx context.Context, pool *pgxpool.Pool) ([]inventory.RetailItem, error) {
	rows, err := pool.Query(ctx, `select id, name, category, spec, price_cents, cost_cents, stock, active
		from retail_items where archived_at is null and active and stock > 0 order by name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []inventory.RetailItem
	for rows.Next() {
		var it inventory.RetailItem
		if err := rows.Scan(&it.ID, &it.Name, &it.Category, &it.Spec, &it.PriceCents, &it.CostCents, &it.Stock, &it.Active); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
