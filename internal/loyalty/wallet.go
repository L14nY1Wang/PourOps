package loyalty

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

// ---------- 储值与积分账本 ----------

type BalanceTxn struct {
	ID                  int64
	MemberID            int64
	Kind                string
	DeltaCents          int
	PrincipalDeltaCents int
	BalanceAfterCents   int
	PayMethod           string
	PaymentID           *int64
	Actor               string
	Note                string
	CreatedAt           time.Time
}

func (t BalanceTxn) KindText() string {
	switch t.Kind {
	case "recharge":
		return "充值本金"
	case "recharge_bonus":
		return "充值赠金"
	case "consume":
		return "消费扣款"
	case "adjust":
		return "人工调账"
	case "refund":
		return "退回余额"
	case "pass_buy":
		return "余额购月卡"
	default:
		return t.Kind
	}
}
func (t BalanceTxn) DeltaText() string        { return platform.MoneyText(t.DeltaCents) }
func (t BalanceTxn) BalanceAfterText() string { return platform.PriceText(t.BalanceAfterCents) }
func (t BalanceTxn) CreatedText() string      { return platform.DateTimeText(&t.CreatedAt) }

type PointTxn struct {
	ID          int64
	MemberID    int64
	Kind        string
	DeltaPoints int
	PointsAfter int
	PaymentID   *int64
	Actor       string
	Note        string
	CreatedAt   time.Time
}

func (t PointTxn) KindText() string {
	switch t.Kind {
	case "earn":
		return "消费攒分"
	case "redeem":
		return "积分抵现"
	case "adjust":
		return "人工调整"
	default:
		return t.Kind
	}
}
func (t PointTxn) DeltaText() string {
	if t.DeltaPoints > 0 {
		return "+" + strconv.Itoa(t.DeltaPoints)
	}
	return strconv.Itoa(t.DeltaPoints)
}
func (t PointTxn) CreatedText() string { return platform.DateTimeText(&t.CreatedAt) }

type RechargeResult struct {
	MemberID          int64
	MemberName        string
	MemberPhone       string
	PayCents          int
	BonusCents        int
	BalanceAfterCents int
	PayMethod         string
	Replayed          bool
}

// RechargeMemberTx 在已有事务中执行会员储值充值（本金 + 可选赠金），支持按 kind 隔离的幂等键并同事务记营运流水。
func RechargeMemberTx(ctx context.Context, tx pgx.Tx, memberID int64, payCents, bonusCents int, payMethod, note, idemKey string) (RechargeResult, error) {
	if payCents <= 0 || payCents > maxMoneyCents {
		return RechargeResult{}, platform.UserErr("充值实收金额需在 ¥0.01 到 ¥100,000 之间")
	}
	if bonusCents < 0 || bonusCents > maxMoneyCents {
		return RechargeResult{}, platform.UserErr("充值赠金需在 0 到 ¥100,000 之间")
	}
	method, err := normalizeRechargePayMethod(payMethod)
	if err != nil {
		return RechargeResult{}, err
	}
	if method == "balance" {
		return RechargeResult{}, platform.UserErr("储值充值不能用储值余额支付")
	}
	note, err = validateLoyaltyNote(note)
	if err != nil {
		return RechargeResult{}, err
	}
	idemKey = NormalizeIdempotencyKey(idemKey)

	var name, phone string
	var balance, principal int
	var active bool
	err = tx.QueryRow(ctx, `select name, phone, balance_cents, principal_balance_cents, active
		from members where id=$1 for update`, memberID).Scan(&name, &phone, &balance, &principal, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return RechargeResult{}, platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return RechargeResult{}, err
	}

	if idemKey != "" {
		var prevID int64
		var prevDelta, prevBalanceAfter int
		var prevMethod string
		var prevCreated time.Time
		err := tx.QueryRow(ctx, `select id, delta_cents, balance_after_cents, pay_method, created_at
			from member_balance_txns
			where member_id=$1 and kind='recharge' and idempotency_key=$2`, memberID, idemKey).
			Scan(&prevID, &prevDelta, &prevBalanceAfter, &prevMethod, &prevCreated)
		if err == nil {
			if prevMethod == "" {
				prevMethod = method
			}
			var prevBonus, bonusAfter int
			berr := tx.QueryRow(ctx, `select delta_cents, balance_after_cents
				from member_balance_txns
				where member_id=$1 and kind='recharge_bonus' and idempotency_key=$2`, memberID, idemKey).
				Scan(&prevBonus, &bonusAfter)
			if errors.Is(berr, pgx.ErrNoRows) {
				// 兼容迁移前未在 recharge_bonus 行写幂等键的历史记录
				berr = tx.QueryRow(ctx, `select delta_cents, balance_after_cents
					from member_balance_txns
					where member_id=$1 and kind='recharge_bonus' and id = $2 + 1 and created_at = $3`,
					memberID, prevID, prevCreated).Scan(&prevBonus, &bonusAfter)
			}
			if berr == nil {
				prevBalanceAfter = bonusAfter
			} else if !errors.Is(berr, pgx.ErrNoRows) {
				return RechargeResult{}, berr
			}
			return RechargeResult{
				MemberID:          memberID,
				MemberName:        name,
				MemberPhone:       phone,
				PayCents:          prevDelta,
				BonusCents:        prevBonus,
				BalanceAfterCents: prevBalanceAfter,
				PayMethod:         prevMethod,
				Replayed:          true,
			}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return RechargeResult{}, err
		}
	}
	if !active {
		return RechargeResult{}, platform.UserErr("该会员已停用，无法充值")
	}

	actor := platform.OperationActor(ctx)
	totalAdd := int64(payCents) + int64(bonusCents)
	if int64(balance)+totalAdd > math.MaxInt32 {
		return RechargeResult{}, platform.UserErr("储值余额超出系统上限")
	}

	var afterBonus int
	if err := tx.QueryRow(ctx, `update members
		set balance_cents = balance_cents + $2,
		    principal_balance_cents = least(balance_cents + $2, principal_balance_cents + $3),
		    updated_at = now()
		where id = $1
		returning balance_cents`, memberID, int(totalAdd), payCents).Scan(&afterBonus); err != nil {
		return RechargeResult{}, err
	}
	afterPay := afterBonus - bonusCents

	var idemPtr *string
	if idemKey != "" {
		idemPtr = &idemKey
	}
	if _, err := tx.Exec(ctx, `insert into member_balance_txns
		(member_id, kind, delta_cents, principal_delta_cents, balance_after_cents, pay_method, actor, note, idempotency_key)
		values ($1, 'recharge', $2, $2, $3, $4, $5, $6, $7)`,
		memberID, payCents, afterPay, method, actor, note, idemPtr); err != nil {
		return RechargeResult{}, err
	}
	if bonusCents > 0 {
		if _, err := tx.Exec(ctx, `insert into member_balance_txns
			(member_id, kind, delta_cents, principal_delta_cents, balance_after_cents, pay_method, actor, note, idempotency_key)
			values ($1, 'recharge_bonus', $2, 0, $3, $4, $5, $6, $7)`,
			memberID, bonusCents, afterBonus, method, actor, note, idemPtr); err != nil {
			return RechargeResult{}, err
		}
	}

	detail := fmt.Sprintf("实充 %s", platform.PriceText(payCents))
	if bonusCents > 0 {
		detail += fmt.Sprintf(" · 赠金 %s", platform.PriceText(bonusCents))
	}
	detail += fmt.Sprintf(" · 充后余额 %s", platform.PriceText(afterBonus))
	if err := platform.LogOperation(ctx, tx, platform.OpMemberRecharge, platform.MemberSubject(name, phone), detail); err != nil {
		return RechargeResult{}, err
	}
	return RechargeResult{
		MemberID:          memberID,
		MemberName:        name,
		MemberPhone:       phone,
		PayCents:          payCents,
		BonusCents:        bonusCents,
		BalanceAfterCents: afterBonus,
		PayMethod:         method,
	}, nil
}

// RechargeMember 会员储值充值（本金 + 可选赠金），支持幂等键并同事务记营运流水。
func RechargeMember(ctx context.Context, pool *pgxpool.Pool, memberID int64, payCents, bonusCents int, payMethod, note, idemKey string) (RechargeResult, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return RechargeResult{}, err
	}
	defer tx.Rollback(ctx)
	res, err := RechargeMemberTx(ctx, tx, memberID, payCents, bonusCents, payMethod, note, idemKey)
	if err != nil {
		return RechargeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RechargeResult{}, err
	}
	return res, nil
}

// AdjustMemberBalance 人工调账储值余额（正增负减，禁止减成负数），写不可变台账与营运流水。
func AdjustMemberBalance(ctx context.Context, pool *pgxpool.Pool, memberID int64, deltaCents int, note string) error {
	return AdjustMemberBalanceWithIdem(ctx, pool, memberID, deltaCents, note, "")
}

// AdjustMemberBalanceWithIdem 支持按 kind='adjust' 隔离幂等键的人工余额调账，防止重复提交双重调账。
func AdjustMemberBalanceWithIdem(ctx context.Context, pool *pgxpool.Pool, memberID int64, deltaCents int, note, idemKey string) error {
	if deltaCents == 0 {
		return platform.UserErr("调账金额不能为 0")
	}
	if deltaCents > maxMoneyCents || deltaCents < -maxMoneyCents {
		return platform.UserErr("单次调账金额不能超过 ¥100,000")
	}
	note, err := validateLoyaltyNote(note)
	if err != nil {
		return err
	}
	if note == "" {
		return platform.UserErr("人工调整余额必须填写原因备注")
	}
	idemKey = NormalizeIdempotencyKey(idemKey)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var name, phone string
	var bal, principal int
	err = tx.QueryRow(ctx, `select name, phone, balance_cents, principal_balance_cents from members where id=$1 for update`, memberID).
		Scan(&name, &phone, &bal, &principal)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return err
	}
	if idemKey != "" {
		var exists bool
		if err := tx.QueryRow(ctx, `select exists(select 1 from member_balance_txns where member_id=$1 and kind='adjust' and idempotency_key=$2)`,
			memberID, idemKey).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return tx.Commit(ctx)
		}
	}
	if int64(bal)+int64(deltaCents) > math.MaxInt32 {
		return platform.UserErr("调整后余额超出系统上限")
	}
	if bal+deltaCents < 0 {
		return platform.UserErr("调整后余额不能为负")
	}

	var principalDelta int
	if deltaCents < 0 {
		principalDelta = -roundPrincipalDelta(principal, bal, -deltaCents)
	}

	var newBal, newPrincipal int
	err = tx.QueryRow(ctx, `update members
		set balance_cents = balance_cents + $2,
		    principal_balance_cents = greatest(0, least(balance_cents + $2, principal_balance_cents + $3)),
		    updated_at = now()
		where id = $1 and balance_cents + $2 >= 0
		returning balance_cents, principal_balance_cents`,
		memberID, deltaCents, principalDelta).Scan(&newBal, &newPrincipal)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("调整后余额不能为负")
	}
	if err != nil {
		return err
	}
	actualPrincipalDelta := newPrincipal - principal

	var idemPtr *string
	if idemKey != "" {
		idemPtr = &idemKey
	}
	if _, err := tx.Exec(ctx, `insert into member_balance_txns
		(member_id, kind, delta_cents, principal_delta_cents, balance_after_cents, actor, note, idempotency_key)
		values ($1, 'adjust', $2, $3, $4, $5, $6, $7)`,
		memberID, deltaCents, actualPrincipalDelta, newBal, platform.OperationActor(ctx), note, idemPtr); err != nil {
		return err
	}
	detail := fmt.Sprintf("余额调整 %s · 调后 %s · %s", platform.MoneyText(deltaCents), platform.PriceText(newBal), note)
	if err := platform.LogOperation(ctx, tx, platform.OpMemberAdjust, platform.MemberSubject(name, phone), detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AdjustMemberPoints 人工调整积分（正增负减，禁止减成负数），写不可变台账与营运流水。
func AdjustMemberPoints(ctx context.Context, pool *pgxpool.Pool, memberID int64, deltaPoints int, note string) error {
	return AdjustMemberPointsWithIdem(ctx, pool, memberID, deltaPoints, note, "")
}

// AdjustMemberPointsWithIdem 支持幂等键的人工积分调账，防止重复提交双重调账并防止 int32 溢出。
func AdjustMemberPointsWithIdem(ctx context.Context, pool *pgxpool.Pool, memberID int64, deltaPoints int, note, idemKey string) error {
	if deltaPoints == 0 {
		return platform.UserErr("调整积分不能为 0")
	}
	if deltaPoints > maxAdjustPoints || deltaPoints < -maxAdjustPoints {
		return platform.UserErr("单次积分调整幅度不能超过 1,000,000")
	}
	note, err := validateLoyaltyNote(note)
	if err != nil {
		return err
	}
	if note == "" {
		return platform.UserErr("人工调整积分必须填写原因备注")
	}
	idemKey = NormalizeIdempotencyKey(idemKey)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var name, phone string
	var points int
	err = tx.QueryRow(ctx, `select name, phone, points from members where id=$1 for update`, memberID).
		Scan(&name, &phone, &points)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return err
	}
	if idemKey != "" {
		var exists bool
		if err := tx.QueryRow(ctx, `select exists(select 1 from member_point_txns where member_id=$1 and idempotency_key=$2)`,
			memberID, idemKey).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return tx.Commit(ctx)
		}
	}
	if int64(points)+int64(deltaPoints) > math.MaxInt32 {
		return platform.UserErr("调整后积分超出系统上限")
	}
	if points+deltaPoints < 0 {
		return platform.UserErr("调整后积分不能为负")
	}

	var newPoints int
	err = tx.QueryRow(ctx, `update members
		set points = points + $2, updated_at = now()
		where id = $1 and points + $2 >= 0
		returning points`, memberID, deltaPoints).Scan(&newPoints)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("调整后积分不能为负")
	}
	if err != nil {
		return err
	}

	var idemPtr *string
	if idemKey != "" {
		idemPtr = &idemKey
	}
	if _, err := tx.Exec(ctx, `insert into member_point_txns
		(member_id, kind, delta_points, points_after, actor, note, idempotency_key)
		values ($1, 'adjust', $2, $3, $4, $5, $6)`,
		memberID, deltaPoints, newPoints, platform.OperationActor(ctx), note, idemPtr); err != nil {
		return err
	}
	detail := fmt.Sprintf("积分调整 %+d · 调后 %d · %s", deltaPoints, newPoints, note)
	if err := platform.LogOperation(ctx, tx, platform.OpMemberAdjust, platform.MemberSubject(name, phone), detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
