package pos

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

	"pourops/internal/inventory"
	"pourops/internal/loyalty"
	"pourops/internal/platform"
)

// RefundReceipt 描述整笔收款退款/冲正事务提交后的完整回执。
type RefundReceipt struct {
	RefundID               int64
	PaymentID              int64
	OrderID                int64
	Spot                   string
	SpotLabel              string
	AmountCents            int
	BalanceRefundCents     int
	PrincipalRefundCents   int
	ExternalRefundCents    int
	PointsDelta            int
	PassCupsRestored       int
	PassRecognizedReversed int
	VoidedPours            int
	HadRetailSale          bool
	ScreenChanged          bool
}

// VoidPayment 在单个事务内执行整笔收款的退款/冲正（不可逆、幂等拦截重复冲正）：
// 严格先无锁查询 order_id，再按系统全局锁序 orders -> payments -> order_free_flows -> members -> member_passes -> kegs -> retail_items 加锁，
// 同步冲正会员储值本金/月卡配额与权责/积分/累计消费、桶装售出与已结桶成本差额、零售库存与流水，写入 payment_refunds 与营运流水。
func VoidPayment(ctx context.Context, pool *pgxpool.Pool, paymentID int64, note string) (RefundReceipt, error) {
	if paymentID <= 0 {
		return RefundReceipt{}, platform.UserErr("找不到这笔支付记录")
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > 200 {
		return RefundReceipt{}, platform.UserErr("退款备注最多 200 字")
	}

	var preOrderID int64
	err := pool.QueryRow(ctx, `select order_id from payments where id=$1`, paymentID).Scan(&preOrderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefundReceipt{}, platform.UserErr("找不到这笔支付记录")
	}
	if err != nil {
		return RefundReceipt{}, err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return RefundReceipt{}, err
	}
	defer tx.Rollback(ctx)

	// 1. 先锁 orders 行（严格保持全局锁序首位）
	var spotKey string
	err = tx.QueryRow(ctx, `select spot from orders where id=$1 for update`, preOrderID).Scan(&spotKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefundReceipt{}, platform.UserErr("找不到这笔支付对应的订单")
	}
	if err != nil {
		return RefundReceipt{}, err
	}
	spotLbl := SpotLabel(spotKey)

	// 2. 锁 payments 行并校验未重复退款
	var orderID int64
	var amountCents, balancePaidCents, pointsSpent, pointsEarned int
	var method string
	var memberID, freeFlowID *int64
	var refundedAt *time.Time
	err = tx.QueryRow(ctx, `select order_id, amount_cents, balance_paid_cents,
		member_id, points_spent, points_earned, method, free_flow_id, refunded_at
		from payments where id=$1 for update`, paymentID).
		Scan(&orderID, &amountCents, &balancePaidCents,
			&memberID, &pointsSpent, &pointsEarned, &method, &freeFlowID, &refundedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefundReceipt{}, platform.UserErr("找不到这笔支付记录")
	}
	if err != nil {
		return RefundReceipt{}, err
	}
	if orderID != preOrderID {
		return RefundReceipt{}, platform.UserErr("支付记录归属订单异常，请刷新重试")
	}
	if refundedAt != nil {
		return RefundReceipt{}, platform.UserErr("这笔支付已经退款冲正，请勿重复操作")
	}

	balanceRefund := max(0, min(balancePaidCents, amountCents))
	externalRefund := max(0, amountCents-balanceRefund)

	// 3. 若本笔支付是单人畅饮开通收费单，按锁序锁 order_free_flows 并立即终止该生效中的畅饮会话
	if freeFlowID != nil && *freeFlowID > 0 {
		var isFFPurchase bool
		if err := tx.QueryRow(ctx, `select exists(
			select 1 from order_items where payment_id=$1 and kind='free_flow'
		)`, paymentID).Scan(&isFFPurchase); err != nil {
			return RefundReceipt{}, err
		}
		if isFFPurchase {
			var ffStatus string
			ferr := tx.QueryRow(ctx, `select status from order_free_flows where id=$1 for update`, *freeFlowID).Scan(&ffStatus)
			if ferr != nil && !errors.Is(ferr, pgx.ErrNoRows) {
				return RefundReceipt{}, ferr
			}
			if ferr == nil && ffStatus == "active" {
				if _, err := tx.Exec(ctx, `update order_free_flows set status='ended', ended_at=now() where id=$1`, *freeFlowID); err != nil {
					return RefundReceipt{}, err
				}
				if _, err := tx.Exec(ctx, `update orders set closed_at=now()
					where id=$1 and closed_at is null
					  and not exists (select 1 from order_items where order_id=$1 and paid_at is null)`, orderID); err != nil {
					return RefundReceipt{}, err
				}
			}
		}
	}

	// 4. 判断同单是否仍有其他未退款正金额支付，用于决定是否回减会员 lifetime_orders
	var otherPos bool
	if err := tx.QueryRow(ctx, `select exists(
		select 1 from payments
		where order_id=$1 and id<>$2 and amount_cents > 0 and refunded_at is null
	)`, orderID, paymentID).Scan(&otherPos); err != nil {
		return RefundReceipt{}, err
	}

	// 5. 按锁序先冲正会员权益（内部锁 members -> member_passes）
	var loyaltyRes loyalty.CheckoutReverseResult
	if memberID != nil && *memberID > 0 {
		revNote := note
		if revNote == "" {
			revNote = fmt.Sprintf("%s 支付单 #%d 退款冲正", spotLbl, paymentID)
		}
		loyaltyRes, err = loyalty.ReverseCheckoutLoyaltyTx(ctx, tx, loyalty.CheckoutReverseParams{
			PaymentID:                     paymentID,
			OrderID:                       orderID,
			MemberID:                      *memberID,
			OrderHasOtherPositivePayments: otherPos,
			AmountCents:                   amountCents,
			BalancePaidCents:              balanceRefund,
			PointsEarned:                  pointsEarned,
			PointsSpent:                   pointsSpent,
			Note:                          revNote,
		})
		if err != nil {
			return RefundReceipt{}, err
		}
	}

	// 6. 按锁序冲正桶装出酒（内部按 keg_id ASC FOR UPDATE 锁 kegs）
	voidedPours, err := inventory.VoidKegPoursByPaymentTx(ctx, tx, paymentID)
	if err != nil {
		return RefundReceipt{}, err
	}

	// 7. 按锁序冲正零售销售并回补库存（内部按 item_id ASC FOR UPDATE 锁 retail_items）
	var hadRetailSale bool
	if err := tx.QueryRow(ctx, `select exists(
		select 1 from retail_sales where payment_id=$1 and voided_at is null
	)`, paymentID).Scan(&hadRetailSale); err != nil {
		return RefundReceipt{}, err
	}
	if err := inventory.VoidRetailSaleByPaymentTx(ctx, tx, paymentID); err != nil {
		return RefundReceipt{}, err
	}

	// 8. 写入只追加退款台账并标记 payments 已全额退款
	actor := platform.OperationActor(ctx)
	var refundID int64
	if err := tx.QueryRow(ctx, `insert into payment_refunds
		(payment_id, order_id, amount_cents, balance_refund_cents, principal_refund_cents,
		 external_refund_cents, points_delta, pass_cups_restored, actor, note)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		returning id`,
		paymentID, orderID, amountCents, balanceRefund, loyaltyRes.PrincipalRefundCents,
		externalRefund, loyaltyRes.PointsDelta, loyaltyRes.PassCupsRestored, actor, note).Scan(&refundID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return RefundReceipt{}, platform.UserErr("这笔支付已经退款冲正，请勿重复操作")
		}
		return RefundReceipt{}, err
	}
	if _, err := tx.Exec(ctx, `update payments
		set refunded_cents = amount_cents, refunded_at = now()
		where id=$1`, paymentID); err != nil {
		return RefundReceipt{}, err
	}

	// 9. 同事务写入营运流水
	detail := fmt.Sprintf("支付单 #%d 退款冲正 %s（%s）", paymentID, platform.PriceText(amountCents), PayMethodLabel(method))
	var parts []string
	if balanceRefund > 0 {
		parts = append(parts, fmt.Sprintf("退回储值 %s（本金 %s）",
			platform.PriceText(balanceRefund), platform.PriceText(loyaltyRes.PrincipalRefundCents)))
	}
	if externalRefund > 0 {
		parts = append(parts, fmt.Sprintf("外部实收退回 %s", platform.PriceText(externalRefund)))
	}
	if loyaltyRes.PassCupsRestored > 0 {
		parts = append(parts, fmt.Sprintf("恢复月卡 %d 杯", loyaltyRes.PassCupsRestored))
	}
	if loyaltyRes.PointsDelta != 0 {
		parts = append(parts, fmt.Sprintf("积分变动 %+d", loyaltyRes.PointsDelta))
	}
	if voidedPours > 0 {
		parts = append(parts, fmt.Sprintf("冲正桶装出酒 %d 笔", voidedPours))
	}
	if hadRetailSale {
		parts = append(parts, "回补零售库存")
	}
	if len(parts) > 0 {
		detail += " · " + strings.Join(parts, "，")
	}
	if note != "" {
		detail += " · " + note
	}
	if err := platform.LogOperation(ctx, tx, platform.OpPaymentRefund, spotLbl, detail); err != nil {
		return RefundReceipt{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return RefundReceipt{}, err
	}

	return RefundReceipt{
		RefundID:               refundID,
		PaymentID:              paymentID,
		OrderID:                orderID,
		Spot:                   spotKey,
		SpotLabel:              spotLbl,
		AmountCents:            amountCents,
		BalanceRefundCents:     balanceRefund,
		PrincipalRefundCents:   loyaltyRes.PrincipalRefundCents,
		ExternalRefundCents:    externalRefund,
		PointsDelta:            loyaltyRes.PointsDelta,
		PassCupsRestored:       loyaltyRes.PassCupsRestored,
		PassRecognizedReversed: loyaltyRes.PassRecognizedReversed,
		VoidedPours:            voidedPours,
		HadRetailSale:          hadRetailSale,
		ScreenChanged:          voidedPours > 0 || hadRetailSale,
	}, nil
}
