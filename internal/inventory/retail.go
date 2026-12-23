package inventory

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
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

const LowStockThreshold = 3

type RetailItem struct {
	ID         int64
	Name       string
	Category   string
	Spec       string
	PriceCents int
	CostCents  int
	Stock      int
	Active     bool
}

var RetailCategories = []string{"罐装", "瓶装", "小食", "周边", "其他"}

func (it RetailItem) Price() string    { return platform.PriceText(it.PriceCents) }
func (it RetailItem) Cost() string     { return platform.PriceText(it.CostCents) }
func (it RetailItem) ProfitCents() int { return it.PriceCents - it.CostCents }
func (it RetailItem) Profit() string   { return platform.MoneyText(it.ProfitCents()) }
func (it RetailItem) StockValue() int  { return it.Stock * it.CostCents }
func (it RetailItem) PriceInput() string {
	return platform.MoneyInput(it.PriceCents)
}
func (it RetailItem) CostInput() string {
	return platform.MoneyInput(it.CostCents)
}

// LowStockItem 表示库存变动后跌入低库存/售罄阈值的商品快照，供事务提交后发布预警事件。
type LowStockItem struct {
	ItemID int64
	Name   string
	Stock  int
	Active bool
}

// SaleLine 是收银台里的一行：确定了的商品 + 份数（可选折扣后实收总额 NetCents）。
type SaleLine struct {
	Item     RetailItem
	Qty      int
	NetCents *int
}

// RetailSaleLine 是 SaleLine 的类型别名，便于 POS 与账务调用方以语义更清晰的名称构造零售销售行。
type RetailSaleLine = SaleLine

// RetailStats 是零售页顶部的几个数字。
type RetailStats struct {
	TodayRev   int
	TodayCost  int
	MonthRev   int
	MonthCost  int
	StockValue int
	LowCount   int
	SKUs       int
}

func (r RetailStats) TodayRevText() string    { return platform.PriceText(r.TodayRev) }
func (r RetailStats) TodayProfitText() string { return platform.MoneyText(r.TodayRev - r.TodayCost) }
func (r RetailStats) MonthRevText() string    { return platform.PriceText(r.MonthRev) }
func (r RetailStats) MonthProfitText() string { return platform.MoneyText(r.MonthRev - r.MonthCost) }
func (r RetailStats) StockValueText() string  { return platform.PriceText(r.StockValue) }

type StockMove struct {
	Delta     int
	Reason    string
	CreatedAt time.Time
}

func (m StockMove) When() string { return platform.TimeText(&m.CreatedAt) }
func (m StockMove) DeltaText() string {
	if m.Delta > 0 {
		return "+" + strconv.Itoa(m.Delta)
	}
	return strconv.Itoa(m.Delta)
}

func ListRetail(ctx context.Context, pool *pgxpool.Pool) ([]RetailItem, error) {
	rows, err := pool.Query(ctx, `select id, name, category, spec, price_cents, cost_cents, stock, active
		from retail_items where archived_at is null order by active desc, category, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RetailItem
	for rows.Next() {
		var it RetailItem
		if err := rows.Scan(&it.ID, &it.Name, &it.Category, &it.Spec, &it.PriceCents, &it.CostCents, &it.Stock, &it.Active); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func GetRetail(ctx context.Context, pool *pgxpool.Pool, id int64) (RetailItem, error) {
	var it RetailItem
	err := pool.QueryRow(ctx, `select id, name, category, spec, price_cents, cost_cents, stock, active
		from retail_items where id=$1 and archived_at is null`, id).
		Scan(&it.ID, &it.Name, &it.Category, &it.Spec, &it.PriceCents, &it.CostCents, &it.Stock, &it.Active)
	return it, err
}

func SaveRetail(ctx context.Context, pool *pgxpool.Pool, it RetailItem) (int64, *LowStockItem, error) {
	return SaveRetailWithExpected(ctx, pool, it, nil)
}

func SaveRetailWithExpected(ctx context.Context, pool *pgxpool.Pool, it RetailItem, expectedStock *int) (int64, *LowStockItem, error) {
	it.Name = strings.TrimSpace(it.Name)
	it.Category = strings.TrimSpace(it.Category)
	it.Spec = strings.TrimSpace(it.Spec)
	if it.Name == "" {
		return 0, nil, platform.UserErr("商品名不能为空")
	}
	if len([]rune(it.Name)) > 120 {
		return 0, nil, platform.UserErr("商品名过长（最多 120 字）")
	}
	if len([]rune(it.Category)) > 50 {
		return 0, nil, platform.UserErr("分类名称过长（最多 50 字）")
	}
	if len([]rune(it.Spec)) > 80 {
		return 0, nil, platform.UserErr("规格过长（最多 80 字）")
	}
	if it.Stock < 0 {
		return 0, nil, platform.UserErr("库存不能为负")
	}
	if it.PriceCents < 0 || it.CostCents < 0 {
		return 0, nil, platform.UserErr("售价和成本不能为负")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback(ctx)

	if it.ID == 0 {
		var id int64
		newActive := it.Active && it.Stock > 0
		if err := tx.QueryRow(ctx, `insert into retail_items (name, category, spec, price_cents, cost_cents, stock, active)
			values ($1,$2,$3,$4,$5,$6, ($7 and $6 > 0)) returning id`,
			it.Name, it.Category, it.Spec, it.PriceCents, it.CostCents, it.Stock, it.Active).Scan(&id); err != nil {
			return 0, nil, err
		}
		if it.Stock > 0 {
			if _, err := tx.Exec(ctx, `insert into retail_moves (item_id, delta, reason) values ($1,$2,'入库')`,
				id, it.Stock); err != nil {
				return 0, nil, err
			}
			if err := platform.LogOperation(ctx, tx, platform.OpStock, platform.RetailSubject(it.Name),
				fmt.Sprintf("初始库存 %d", it.Stock)); err != nil {
				return 0, nil, err
			}
			if it.Active {
				if err := platform.LogOperation(ctx, tx, platform.OpRetailOn, platform.RetailSubject(it.Name),
					fmt.Sprintf("上架 · 库存 %d", it.Stock)); err != nil {
					return 0, nil, err
				}
			}
		}
		var low *LowStockItem
		if newActive && it.Stock > 0 && it.Stock <= LowStockThreshold {
			low = &LowStockItem{ItemID: id, Name: it.Name, Stock: it.Stock, Active: newActive}
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, nil, err
		}
		return id, low, nil
	}

	// 锁住商品行再算库存差值，流水与库存不会打架；库存为 0 的商品不能保存在架。
	var old int
	var oldActive, archived bool
	err = tx.QueryRow(ctx, `select stock, active, archived_at is not null from retail_items where id=$1 for update`,
		it.ID).Scan(&old, &oldActive, &archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, platform.UserErr("商品不存在")
	}
	if err != nil {
		return 0, nil, err
	}
	if archived {
		return 0, nil, platform.UserErr("商品已停用删除，无法编辑")
	}
	finalStock := it.Stock
	if expectedStock != nil {
		if it.Stock == *expectedStock {
			// 未改动库存字段时保留最新并发库存，防止覆盖收银刚扣减的库存。
			finalStock = old
		} else if old != *expectedStock {
			return 0, nil, platform.UserErr(fmt.Sprintf("商品库存刚刚已变动（当前库存 %d），请刷新后再改", old))
		}
	}
	newActive := it.Active && finalStock > 0
	if _, err := tx.Exec(ctx, `update retail_items set name=$2, category=$3, spec=$4, price_cents=$5,
		cost_cents=$6, stock=$7, active=$8 where id=$1`,
		it.ID, it.Name, it.Category, it.Spec, it.PriceCents, it.CostCents, finalStock, newActive); err != nil {
		return 0, nil, err
	}
	if diff := finalStock - old; diff != 0 {
		reason := "调整"
		if diff > 0 {
			reason = "入库"
		}
		if _, err := tx.Exec(ctx, `insert into retail_moves (item_id, delta, reason) values ($1,$2,$3)`,
			it.ID, diff, reason); err != nil {
			return 0, nil, err
		}
		if err := platform.LogOperation(ctx, tx, platform.OpStock, platform.RetailSubject(it.Name),
			fmt.Sprintf("%s %+d，现有 %d", reason, diff, finalStock)); err != nil {
			return 0, nil, err
		}
	}
	if newActive != oldActive {
		kind, verb := platform.OpRetailOff, "下架"
		if newActive {
			kind, verb = platform.OpRetailOn, "上架"
		}
		if err := platform.LogOperation(ctx, tx, kind, platform.RetailSubject(it.Name),
			fmt.Sprintf("%s · 库存 %d", verb, finalStock)); err != nil {
			return 0, nil, err
		}
	}
	var low *LowStockItem
	if (old > LowStockThreshold && finalStock <= LowStockThreshold) || (old > 0 && finalStock == 0) {
		low = &LowStockItem{ItemID: it.ID, Name: it.Name, Stock: finalStock, Active: newActive}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	return it.ID, low, nil
}

// DeleteRetail 软删除零售商品：保留历史销售/库存流水审计，阻止尚有未结 POS 订单的商品删除。
func DeleteRetail(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var name string
	var active bool
	err = tx.QueryRow(ctx, `select name, active from retail_items where id=$1 and archived_at is null for update`, id).Scan(&name, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("商品不存在或已删除")
	}
	if err != nil {
		return err
	}
	var hasOpenOrder bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from order_items where kind='retail' and ref_id=$1 and paid_at is null)`, id).Scan(&hasOpenOrder); err != nil {
		return err
	}
	if hasOpenOrder {
		return platform.UserErr("该商品还有未结账 POS 订单占用，先清理或结清订单")
	}
	if _, err := tx.Exec(ctx, `update retail_items set active=false, archived_at=now() where id=$1`, id); err != nil {
		return err
	}
	if active {
		if err := platform.LogOperation(ctx, tx, platform.OpRetailOff, platform.RetailSubject(name), "删除下架"); err != nil {
			return err
		}
	}
	if err := platform.LogOperation(ctx, tx, platform.OpStock, platform.RetailSubject(name), "删除归档商品"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ToggleRetail 切上下架；库存为 0 时不允许上架（卖光了就下架，补货再手动上架）。
func ToggleRetail(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var oldActive, archived bool
	var stock int
	var name string
	err = tx.QueryRow(ctx, `select active, stock, name, archived_at is not null from retail_items where id=$1 for update`, id).
		Scan(&oldActive, &stock, &name, &archived)
	if errors.Is(err, pgx.ErrNoRows) || archived {
		return platform.UserErr("商品不存在或已删除")
	}
	if err != nil {
		return err
	}
	if !oldActive && stock <= 0 {
		return platform.UserErr("库存为 0，先入库再上架")
	}
	newActive := !oldActive
	if _, err := tx.Exec(ctx, `update retail_items set active=$2 where id=$1`, id, newActive); err != nil {
		return err
	}
	kind, verb := platform.OpRetailOff, "下架"
	if newActive {
		kind, verb = platform.OpRetailOn, "上架"
	}
	if err := platform.LogOperation(ctx, tx, kind, platform.RetailSubject(name),
		fmt.Sprintf("%s · 现有 %d", verb, stock)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SellRetail 是独立事务版零售结账，仅供测试与内部补录使用；正式 POS 结账必须在
// pos.PayItemsWithGateway 的同一事务内调用 SellRetailTx，确保扣库存与 payments 记账原子提交。
func SellRetail(ctx context.Context, pool *pgxpool.Pool, lines []SaleLine) (int64, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	id, _, err := SellRetailTx(ctx, tx, lines)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

// SellRetailTx 在调用方的事务里结账：按固定 ID 升序加锁、扣库存、写订单与明细、记库存流水，并返回跨阈值低库存预警。
// 售价用传入的单价（点餐单按下单时的价），成本取数据库当前值；不关联支付单（兼容旧调用与手工测试）。
func SellRetailTx(ctx context.Context, tx pgx.Tx, lines []SaleLine) (int64, []LowStockItem, error) {
	return SellRetailWithPaymentTx(ctx, tx, lines, nil)
}

// SellRetailForPaymentTx 在调用方事务里完成零售结账并关联 POS payment_id，使用 int64 累加金额与成本防溢出。
func SellRetailForPaymentTx(ctx context.Context, tx pgx.Tx, lines []RetailSaleLine, paymentID *int64, note string) (int64, error) {
	id, _, err := sellRetailTx(ctx, tx, lines, paymentID, note)
	return id, err
}

// SellRetailWithPaymentTx 与 SellRetailForPaymentTx 同源，同时返回低库存预警列表供调用方在 Commit 后发布领域事件。
func SellRetailWithPaymentTx(ctx context.Context, tx pgx.Tx, lines []SaleLine, paymentID *int64) (int64, []LowStockItem, error) {
	return sellRetailTx(ctx, tx, lines, paymentID, "")
}

func sellRetailTx(ctx context.Context, tx pgx.Tx, lines []SaleLine, paymentID *int64, _ string) (int64, []LowStockItem, error) {
	if len(lines) == 0 {
		return 0, nil, platform.UserErr("这一单里没有商品")
	}
	needQty := make(map[int64]int, len(lines))
	reqName := make(map[int64]string, len(lines))
	ids := make([]int64, 0, len(lines))
	for _, l := range lines {
		if l.Qty <= 0 {
			return 0, nil, platform.UserErr("数量要大于 0")
		}
		if l.Item.PriceCents < 0 {
			return 0, nil, platform.UserErr("售价不能为负")
		}
		if _, seen := needQty[l.Item.ID]; !seen {
			ids = append(ids, l.Item.ID)
			reqName[l.Item.ID] = l.Item.Name
		}
		if int64(needQty[l.Item.ID])+int64(l.Qty) > math.MaxInt32 {
			return 0, nil, platform.UserErr("零售商品数量超出上限")
		}
		needQty[l.Item.ID] += l.Qty
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	type itemSnap struct {
		name      string
		cost      int
		origStock int
		curStock  int
		origAct   bool
		curAct    bool
	}
	snaps := make(map[int64]*itemSnap, len(ids))
	rows, err := tx.Query(ctx, `select id, name, cost_cents, stock, active, archived_at is not null
		from retail_items where id = any($1::bigint[]) order by id for update`, ids)
	if err != nil {
		return 0, nil, err
	}
	for rows.Next() {
		var id int64
		var s itemSnap
		var archived bool
		if err := rows.Scan(&id, &s.name, &s.cost, &s.origStock, &s.origAct, &archived); err != nil {
			rows.Close()
			return 0, nil, err
		}
		if archived {
			rows.Close()
			return 0, nil, platform.UserErr("「" + s.name + "」已停用删除，不能售出")
		}
		if s.cost < 0 {
			rows.Close()
			return 0, nil, platform.UserErr("「" + s.name + "」成本不能为负")
		}
		if s.origStock < needQty[id] {
			rows.Close()
			return 0, nil, platform.UserErr("「" + reqName[id] + "」库存不够了")
		}
		s.curStock = s.origStock
		s.curAct = s.origAct
		snaps[id] = &s
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	for _, id := range ids {
		if _, ok := snaps[id]; !ok {
			return 0, nil, platform.UserErr("「" + reqName[id] + "」不存在")
		}
	}

	type line struct {
		id                    int64
		name                  string
		price, cost, qty, net int
	}
	sold := make([]line, 0, len(lines))
	var grossTotal, netTotal, costTotal int64
	for _, l := range lines {
		s := snaps[l.Item.ID]
		lineGross := int64(l.Item.PriceCents) * int64(l.Qty)
		if lineGross > math.MaxInt32 {
			return 0, nil, platform.UserErr("零售商品金额超出上限")
		}
		lineNet := lineGross
		if l.NetCents != nil {
			if *l.NetCents < 0 || int64(*l.NetCents) > lineGross {
				return 0, nil, platform.UserErr("零售商品实收金额无效")
			}
			lineNet = int64(*l.NetCents)
		}
		lineCost := int64(s.cost) * int64(l.Qty)
		if lineCost > math.MaxInt32 {
			return 0, nil, platform.UserErr("零售商品成本超出上限")
		}
		grossTotal += lineGross
		netTotal += lineNet
		costTotal += lineCost
		if grossTotal > math.MaxInt32 || netTotal > math.MaxInt32 || costTotal > math.MaxInt32 {
			return 0, nil, platform.UserErr("零售订单金额或成本超出上限")
		}
		if _, err := tx.Exec(ctx, `update retail_items
			set stock = stock - $2,
			    active = case when stock - $2 > 0 then active else false end
			where id=$1`, l.Item.ID, l.Qty); err != nil {
			return 0, nil, err
		}
		s.curStock -= l.Qty
		if s.curStock == 0 {
			s.curAct = false
		}
		sold = append(sold, line{id: l.Item.ID, name: s.name, price: l.Item.PriceCents, cost: s.cost, qty: l.Qty, net: int(lineNet)})
	}

	var low []LowStockItem
	for _, id := range ids {
		s := snaps[id]
		if s.origAct && !s.curAct {
			if err := platform.LogOperation(ctx, tx, platform.OpRetailOff, platform.RetailSubject(s.name), "下架 · 售罄"); err != nil {
				return 0, nil, err
			}
		}
		if (s.origStock > LowStockThreshold && s.curStock <= LowStockThreshold) || (s.origStock > 0 && s.curStock == 0) {
			low = append(low, LowStockItem{ItemID: id, Name: s.name, Stock: s.curStock, Active: s.curAct})
		}
	}

	discountTotal := max(grossTotal-netTotal, int64(0))
	var saleID int64
	if err := tx.QueryRow(ctx, `insert into retail_sales (total_cents, cost_cents, gross_cents, discount_cents, payment_id)
		values ($1,$2,$3,$4,$5) returning id`,
		int(netTotal), int(costTotal), int(grossTotal), int(discountTotal), paymentID).Scan(&saleID); err != nil {
		return 0, nil, err
	}
	for _, l := range sold {
		if _, err := tx.Exec(ctx, `insert into retail_sale_items (sale_id, item_id, name, qty, price_cents, cost_cents, net_cents)
			values ($1,$2,$3,$4,$5,$6,$7)`, saleID, l.id, l.name, l.qty, l.price, l.cost, l.net); err != nil {
			return 0, nil, err
		}
		if _, err := tx.Exec(ctx, `insert into retail_moves (item_id, delta, reason, ref_id) values ($1,$2,'售出',$3)`,
			l.id, -l.qty, saleID); err != nil {
			return 0, nil, err
		}
	}
	return saleID, low, nil
}

// VoidRetailSaleByPaymentTx 冲正指定支付单关联的全部未作废零售销售记录：
// 锁定 retail_sales 置 voided_at = now()，按 item_id ASC FOR UPDATE 回补库存并写入正向退货流水（幂等）。
func VoidRetailSaleByPaymentTx(ctx context.Context, tx pgx.Tx, paymentID int64) error {
	if paymentID <= 0 {
		return nil
	}
	saleRows, err := tx.Query(ctx, `select id from retail_sales
		where payment_id=$1 and voided_at is null order by id asc for update`, paymentID)
	if err != nil {
		return err
	}
	var saleIDs []int64
	for saleRows.Next() {
		var id int64
		if err := saleRows.Scan(&id); err != nil {
			saleRows.Close()
			return err
		}
		saleIDs = append(saleIDs, id)
	}
	if err := saleRows.Err(); err != nil {
		return err
	}
	if len(saleIDs) == 0 {
		return nil
	}

	if _, err := tx.Exec(ctx, `update retail_sales set voided_at=now() where id = any($1::bigint[])`, saleIDs); err != nil {
		return err
	}

	type restoreMove struct {
		saleID int64
		itemID int64
		qty    int
	}
	itemRows, err := tx.Query(ctx, `select sale_id, item_id, qty from retail_sale_items
		where sale_id = any($1::bigint[]) order by id asc`, saleIDs)
	if err != nil {
		return err
	}
	var moves []restoreMove
	addByItem := make(map[int64]int64)
	var itemIDs []int64
	for itemRows.Next() {
		var saleID int64
		var itemID *int64
		var qty int
		if err := itemRows.Scan(&saleID, &itemID, &qty); err != nil {
			itemRows.Close()
			return err
		}
		if itemID == nil || *itemID <= 0 || qty <= 0 {
			continue
		}
		if _, seen := addByItem[*itemID]; !seen {
			itemIDs = append(itemIDs, *itemID)
		}
		addByItem[*itemID] += int64(qty)
		moves = append(moves, restoreMove{saleID: saleID, itemID: *itemID, qty: qty})
	}
	if err := itemRows.Err(); err != nil {
		return err
	}
	if len(itemIDs) == 0 {
		return nil
	}
	sort.Slice(itemIDs, func(i, j int) bool { return itemIDs[i] < itemIDs[j] })

	lockRows, err := tx.Query(ctx, `select id, stock from retail_items
		where id = any($1::bigint[]) order by id asc for update`, itemIDs)
	if err != nil {
		return err
	}
	existingStock := make(map[int64]int, len(itemIDs))
	for lockRows.Next() {
		var id int64
		var stock int
		if err := lockRows.Scan(&id, &stock); err != nil {
			lockRows.Close()
			return err
		}
		existingStock[id] = stock
	}
	if err := lockRows.Err(); err != nil {
		return err
	}

	for _, id := range itemIDs {
		curStock, ok := existingStock[id]
		if !ok {
			continue
		}
		addQty := addByItem[id]
		if int64(curStock)+addQty > math.MaxInt32 {
			return platform.UserErr("退货回补后零售库存超出上限")
		}
		if _, err := tx.Exec(ctx, `update retail_items set stock = stock + $2 where id=$1`, id, int(addQty)); err != nil {
			return err
		}
	}
	for _, m := range moves {
		if _, ok := existingStock[m.itemID]; !ok {
			continue
		}
		if _, err := tx.Exec(ctx, `insert into retail_moves (item_id, delta, reason, ref_id) values ($1,$2,'退货',$3)`,
			m.itemID, m.qty, m.saleID); err != nil {
			return err
		}
	}
	return nil
}

// RetailStatsSummary 今日与本月零售营收/成本（按营业日 07:00–次日 07:00 划分，与经营概览同源，排除已作废退单）。
func RetailStatsSummary(ctx context.Context, pool *pgxpool.Pool) (RetailStats, error) {
	todayStart := platform.BusinessDayStart(time.Now())
	tomorrowStart := todayStart.AddDate(0, 0, 1)
	monthStart := time.Date(todayStart.Year(), todayStart.Month(), 1, platform.BusinessDayStartHour, 0, 0, 0, platform.ReportZone)

	var st RetailStats
	var todayRev, todayCost, monthRev, monthCost int64
	err := pool.QueryRow(ctx, `
		select coalesce(sum(total_cents) filter (where created_at >= $1 and created_at < $2), 0)::bigint,
		       coalesce(sum(cost_cents)  filter (where created_at >= $1 and created_at < $2), 0)::bigint,
		       coalesce(sum(total_cents) filter (where created_at >= $3 and created_at < $2), 0)::bigint,
		       coalesce(sum(cost_cents)  filter (where created_at >= $3 and created_at < $2), 0)::bigint
		from retail_sales
		where voided_at is null and created_at >= $3 and created_at < $2`,
		todayStart, tomorrowStart, monthStart).Scan(&todayRev, &todayCost, &monthRev, &monthCost)
	if err != nil {
		return RetailStats{}, err
	}
	st.TodayRev = int(todayRev)
	st.TodayCost = int(todayCost)
	st.MonthRev = int(monthRev)
	st.MonthCost = int(monthCost)
	return st, nil
}

// ListMoves 某个商品最近的库存流水。
func ListMoves(ctx context.Context, pool *pgxpool.Pool, itemID int64, limit int) ([]StockMove, error) {
	rows, err := pool.Query(ctx, `select delta, reason, created_at from retail_moves
		where item_id=$1 order by id desc limit $2`, itemID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []StockMove
	for rows.Next() {
		var m StockMove
		if err := rows.Scan(&m.Delta, &m.Reason, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchRetail 列表筛选：关键词、分类、只要低库存、只要在架。
func SearchRetail(ctx context.Context, pool *pgxpool.Pool, q, category string, lowOnly, activeOnly bool) ([]RetailItem, error) {
	q = strings.TrimSpace(q)
	rows, err := pool.Query(ctx, `select id, name, category, spec, price_cents, cost_cents, stock, active
		from retail_items
		where archived_at is null
		  and ($1 = '' or name ilike '%'||$1||'%' or category ilike '%'||$1||'%' or spec ilike '%'||$1||'%')
		  and ($2 = '' or category = $2)
		  and (not $3 or stock <= $5)
		  and (not $4 or active)
		order by active desc, category, name`, q, category, lowOnly, activeOnly, LowStockThreshold)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RetailItem
	for rows.Next() {
		var it RetailItem
		if err := rows.Scan(&it.ID, &it.Name, &it.Category, &it.Spec, &it.PriceCents, &it.CostCents, &it.Stock, &it.Active); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// AddStock 入库/调整：改库存并记一条流水。扣到负数就拒绝，流水的 delta 就是真实变动。
func AddStock(ctx context.Context, pool *pgxpool.Pool, id int64, delta int, reason string) (*LowStockItem, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var oldActive, archived bool
	var oldStock int
	var name string
	err = tx.QueryRow(ctx, `select active, stock, name, archived_at is not null from retail_items where id=$1 for update`, id).
		Scan(&oldActive, &oldStock, &name, &archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, platform.UserErr("商品不存在")
	}
	if err != nil {
		return nil, err
	}
	if archived {
		return nil, platform.UserErr("商品已停用删除，无法调整库存")
	}
	if oldStock+delta < 0 {
		return nil, platform.UserErr("库存不够扣，先核对数量")
	}
	var stock int
	var active bool
	err = tx.QueryRow(ctx, `update retail_items
		set stock = stock + $2,
		    active = case when stock + $2 > 0 then active else false end
		where id=$1 and stock + $2 >= 0
		returning stock, active`, id, delta).Scan(&stock, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, platform.UserErr("库存不够扣，先核对数量")
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `insert into retail_moves (item_id, delta, reason) values ($1,$2,$3)`, id, delta, reason); err != nil {
		return nil, err
	}
	if delta != 0 {
		if err := platform.LogOperation(ctx, tx, platform.OpStock, platform.RetailSubject(name),
			fmt.Sprintf("%s %+d，现有 %d", reason, delta, stock)); err != nil {
			return nil, err
		}
	}
	// 扣到 0 时上面的 SQL 会自动下架；只有原本在架才记这条，避免把补货/普通调整写成下架。
	if oldActive && !active {
		if err := platform.LogOperation(ctx, tx, platform.OpRetailOff, platform.RetailSubject(name), "下架 · 售罄"); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if delta < 0 && ((oldStock > LowStockThreshold && stock <= LowStockThreshold) || (oldStock > 0 && stock == 0)) {
		return &LowStockItem{ItemID: id, Name: name, Stock: stock, Active: active}, nil
	}
	return nil, nil
}
