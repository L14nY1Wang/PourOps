package inventory

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/catalog"
	"pourops/internal/event"
	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/testutil"
	"pourops/migrations"
)

func TestPromoEconomicsAndSeparatedSummary(t *testing.T) {
	now := time.Date(2026, 12, 23, 21, 0, 0, 0, time.Local)

	// 1. 畅饮/月卡导致桶面收款未达 50% 目标，但常规单杯定价正常（6000ml 卖 ¥900 = ¥15/100ml >= 目标线），
	// 不得误诊为“优惠/实售均价低于推荐价”或“建议涨价”。
	kBelow := Keg{
		CapacityML:      20000,
		CostCents:       120000,
		TappedAt:        &now,
		FinishedAt:      &now,
		SoldCups:        48,
		SoldML:          16000,
		RevenueCents:    150000, // 10000ml 常规售出 = ¥1500（达标均价）
		PromoCups:       18,
		PromoPoursML:    6000, // 6000ml 月卡/畅饮 0 元出杯
		PromoGrossCents: 90000,
	}
	eBelow := kBelow.Economics()
	if eBelow.Verdict != "below_target" || !eBelow.HasPromoPours() || eBelow.PromoPoursML != 6000 {
		t.Fatalf("below_target 畅饮桶判定不对: %+v", eBelow)
	}
	if !strings.Contains(eBelow.Diagnosis, "畅饮/月卡消耗") || !strings.Contains(eBelow.Diagnosis, "无需误调") {
		t.Fatalf("畅饮桶 below_target 诊断应提示畅饮/月卡消耗且不误导涨价，实际: %q", eBelow.Diagnosis)
	}

	// 2. 畅饮消耗占大头导致桶面直接收款低于整桶进价（loss），常规付费杯均价仍达标（4000ml 卖 ¥600），
	// 严禁给出“建议按 50% 推荐价上调单杯售价”的误诊。
	kLoss := Keg{
		CapacityML:      20000,
		CostCents:       120000,
		TappedAt:        &now,
		FinishedAt:      &now,
		SoldCups:        48,
		SoldML:          16000,
		RevenueCents:    60000, // 4000ml 付费 @ ¥15/100ml
		PromoCups:       36,
		PromoPoursML:    12000, // 12000ml 畅饮/月卡
		PromoGrossCents: 180000,
	}
	eLoss := kLoss.Economics()
	if eLoss.Verdict != "loss" {
		t.Fatalf("Verdict = %q, want loss", eLoss.Verdict)
	}
	if strings.Contains(eLoss.Diagnosis, "上调单杯售价") || !strings.Contains(eLoss.Diagnosis, "畅饮/月卡消耗") {
		t.Fatalf("畅饮桶亏损不应误诊为建议涨价，实际: %q", eLoss.Diagnosis)
	}

	// 3. KegSummary 正确拆分已结桶实盈亏与在售桶投入/回收。
	kegs := []Keg{
		{CapacityML: 20000, CostCents: 100000, TappedAt: &now, FinishedAt: &now, SoldML: 16000, RevenueCents: 220000, PromoCups: 2, PromoPoursML: 660, PromoGrossCents: 9000},
		{CapacityML: 20000, CostCents: 100000, TappedAt: &now, SoldML: 4000, RevenueCents: 60000, PromoCups: 1, PromoPoursML: 330, PromoGrossCents: 4500},
		{CapacityML: 20000, CostCents: 0, TappedAt: &now, SoldML: 1000, RevenueCents: 15000},
		{CapacityML: 20000, CostCents: 80000, PlacedAt: &now},
	}
	sum := SummarizeKegs(kegs)
	if sum.FinishedRevenueCents != 220000 || sum.FinishedCostCents != 100000 || sum.FinishedProfitCents != 120000 || !sum.FinishedProfitable() {
		t.Fatalf("已结桶实盈亏拆分不对: %+v", sum)
	}
	if sum.ActiveRevenueCents != 60000 || sum.ActiveCostCents != 100000 || sum.ActiveRecoveryPct() != 60 || sum.ActiveGapCents() != 40000 || sum.ActiveUncostedCount != 1 {
		t.Fatalf("在售桶投入/回收拆分不对: %+v", sum)
	}
	if sum.TotalPromoCups != 3 || sum.TotalPromoPoursML != 990 || sum.TotalPromoGrossCents != 13500 {
		t.Fatalf("畅饮/月卡汇总不对: %+v", sum)
	}
	if sum.FinishedRevenueCents+sum.ActiveRevenueCents != sum.TotalRevenueCents ||
		sum.FinishedCostCents+sum.ActiveCostCents != sum.TotalCostCents {
		t.Fatalf("已结+在售汇总与总额不守恒: %+v", sum)
	}
}

func TestDeadlockBPosterBeforeBeerLockOrder(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	store, err := catalog.NewPosterStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := platform.WithActor(context.Background(), "boss")

	pngBytes := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n',
		0x00, 0x00, 0x00, 0x0D, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89,
	}
	posterA, err := store.SaveBytes(pngBytes)
	if err != nil {
		t.Fatal(err)
	}
	posterB, err := store.SaveBytes(pngBytes)
	if err != nil {
		t.Fatal(err)
	}

	beerID, _, err := PurchaseBeerTxWithPosterCleanup(ctx, pool, catalog.Beer{
		Brewery: "锁序厂", Name: "死锁免疫 IPA", Style: "IPA", Category: "IPA", PosterURL: posterA,
	}, 1, 20000, 100000, platform.DefaultBeerCategories)
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	const workers = 12
	errCh := make(chan error, workers*2)
	var wg sync.WaitGroup

	// 并发交错执行：PurchaseBeerTxWithPosterCleanup（含留空继承旧酒标与更换新酒标）vs SaveBeerWithCategories（持 poster 锁再更新 beers）
	for i := range workers {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			pURL := posterA
			if idx%3 == 0 {
				pURL = "" // 继承 existing.PosterURL
			} else if idx%3 == 1 {
				pURL = posterB
			}
			_, _, e := PurchaseBeerTxWithPosterCleanup(runCtx, pool, catalog.Beer{
				Brewery: "锁序厂", Name: "死锁免疫 IPA", Style: "IPA", Category: "IPA", PosterURL: pURL,
			}, 1, 20000, 100000, platform.DefaultBeerCategories)
			if e != nil {
				errCh <- fmt.Errorf("purchase #%d: %w", idx, e)
			}
		}(i)

		go func(idx int) {
			defer wg.Done()
			pURL := posterA
			if idx%2 == 1 {
				pURL = posterB
			}
			tx, e := pool.Begin(runCtx)
			if e != nil {
				errCh <- fmt.Errorf("save begin #%d: %w", idx, e)
				return
			}
			defer tx.Rollback(runCtx)
			_, e = catalog.SaveBeerWithCategories(runCtx, tx, catalog.Beer{
				ID: beerID, Brewery: "锁序厂", Name: "死锁免疫 IPA", Style: "IPA", Category: "IPA", PosterURL: pURL,
			}, platform.DefaultBeerCategories)
			if e != nil {
				errCh <- fmt.Errorf("save #%d: %w", idx, e)
				return
			}
			if e := tx.Commit(runCtx); e != nil {
				errCh <- fmt.Errorf("save commit #%d: %w", idx, e)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)

	for e := range errCh {
		t.Fatalf("并发 Purchase 与 SaveBeer 出现错误（疑似死锁 B 未根治）: %v", e)
	}
}

func TestUntapClockTimestampAndUnpaidOrderGuard(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")

	beerID := invSeedBeer(t, pool, "竞态保护 IPA")
	if err := PurchaseKegs(ctx, pool, beerID, 2, 20000, 100000); err != nil {
		t.Fatal(err)
	}
	if err := TapBeer(ctx, pool, beerID, "01", 20000, 100000); err != nil {
		t.Fatal(err)
	}
	kegID := invKegID(t, pool, beerID, true)

	// 模拟一笔尚未结账的 POS 订单条目，其 added_at 比事务开始时间晚 5 秒。
	var orderID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('table-1') returning id`).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	futureAdded := time.Now().Add(5 * time.Second).Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `insert into order_items (order_id, kind, ref_id, name, unit_cents, ml, qty, added_at)
		values ($1, 'beer', $2, '竞态保护 IPA', 4500, 330, 1, $3)`, orderID, kegID, futureAdded); err != nil {
		t.Fatal(err)
	}

	// 1. SaveKegResultFn 结桶时间早于未付订单 added_at 必须被拒绝。
	k, err := GetKeg(ctx, pool, kegID)
	if err != nil {
		t.Fatal(err)
	}
	tooEarly := futureAdded.Add(-2 * time.Second)
	k.FinishedAt = &tooEarly
	if _, err := SaveKegResultFn(ctx, pool, k); err == nil {
		t.Fatal("结桶时间早于未付 POS 订单 added_at 应当被拒绝")
	} else if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("应返回 UserErr，实际 %v", err)
	}

	// 2. UntapBeerResult 使用 GREATEST(clock_timestamp(), max(unpaid added_at))，finished_at 不得早于 futureAdded。
	untappedID, err := UntapBeerResult(ctx, pool, beerID)
	if err != nil || untappedID != kegID {
		t.Fatalf("UntapBeerResult 失败: id=%d err=%v", untappedID, err)
	}
	after, err := GetKeg(ctx, pool, kegID)
	if err != nil {
		t.Fatal(err)
	}
	if after.FinishedAt == nil || after.FinishedAt.Before(futureAdded) {
		t.Fatalf("UntapBeerResult finished_at=%v 不得早于未付订单 added_at=%v", after.FinishedAt, futureAdded)
	}

	// 验证该未付订单在结桶后仍可通过 CheckKegOrderSnap 正常核销。
	snap := KegOrderSnap{
		ID:         after.ID,
		TappedAt:   after.TappedAt,
		FinishedAt: after.FinishedAt,
		CapacityML: after.CapacityML,
		CostCents:  after.CostCents,
	}
	if err := CheckKegOrderSnap(snap, true, 1, 330, 4500, futureAdded); err != nil {
		t.Fatalf("结桶前已下单的 POS 条目应允许继续核销: %v", err)
	}
}

func TestKegFinishCostFreezeImmutabilityAdjustAndNewTapEvent(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	svc, _, bus := newTestService(t, pool)
	ctx := platform.WithActor(context.Background(), "boss")

	// 1. finish_waste 冻结与整桶成本守恒（含延迟结账冲回）。
	beer1 := invSeedBeer(t, pool, "损耗冻结 IPA")
	if err := TapBeer(ctx, pool, beer1, "01", 20000, 100000); err != nil {
		t.Fatal(err)
	}
	keg1 := invKegID(t, pool, beer1, true)
	// 打出 5000ml，摊销成本 = 25000 分，剩余未摊销 = 75000 分。
	if err := AddPour(ctx, pool, keg1, 10, 5000, 75000); err != nil {
		t.Fatal(err)
	}
	if _, err := UntapBeerResult(ctx, pool, beer1); err != nil {
		t.Fatal(err)
	}
	adjs1, err := ListKegCostAdjustments(ctx, pool, keg1)
	if err != nil {
		t.Fatal(err)
	}
	if len(adjs1) != 1 || adjs1[0].Kind != "finish_waste" || adjs1[0].DeltaCostCents != 75000 || adjs1[0].Actor != "boss" {
		t.Fatalf("结桶 finish_waste 分录不对: %+v", adjs1)
	}
	keg1Row, err := GetKeg(ctx, pool, keg1)
	if err != nil {
		t.Fatal(err)
	}
	if keg1Row.FinishedAt == nil || !adjs1[0].OccurredAt.Equal(*keg1Row.FinishedAt) {
		t.Fatalf("finish_waste occurred_at=%v 应等于 finished_at=%v", adjs1[0].OccurredAt, keg1Row.FinishedAt)
	}

	// 模拟已结桶后有一笔结桶前下单的 POS 延迟结账（1000ml，cost=5000）：自动写反向 overpour_credit=-5000 维持总成本守恒。
	var orderID, payID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('bar-9') returning id`).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, actor)
		values ($1, 15000, 2, 'staff') returning id`, orderID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	txDelay, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap1 := KegOrderSnap{
		ID:         keg1Row.ID,
		TappedAt:   keg1Row.TappedAt,
		FinishedAt: keg1Row.FinishedAt,
		CapacityML: keg1Row.CapacityML,
		CostCents:  keg1Row.CostCents,
	}
	if _, err := AddPourForOrderWithPromoTx(ctx, txDelay, keg1, 2, 1000, 15000, 15000, "", &payID, &snap1); err != nil {
		txDelay.Rollback(ctx)
		t.Fatalf("延迟结账记售出失败: %v", err)
	}
	if err := txDelay.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertKegCostConserved(t, pool, keg1, 100000)

	// 2. 超打冲回（overpour_credit）：打出 22000ml / 20000ml（摊销 110000 > 进价 100000 -> -10000）。
	beer2 := invSeedBeer(t, pool, "超打冲回拉格")
	if err := TapBeer(ctx, pool, beer2, "02", 20000, 100000); err != nil {
		t.Fatal(err)
	}
	keg2 := invKegID(t, pool, beer2, true)
	if err := AddPour(ctx, pool, keg2, 44, 22000, 260000); err != nil {
		t.Fatal(err)
	}
	if _, err := UntapBeerResult(ctx, pool, beer2); err != nil {
		t.Fatal(err)
	}
	adjs2, err := ListKegCostAdjustments(ctx, pool, keg2)
	if err != nil {
		t.Fatal(err)
	}
	if len(adjs2) != 1 || adjs2[0].Kind != "overpour_credit" || adjs2[0].DeltaCostCents != -10000 {
		t.Fatalf("超打结桶 overpour_credit 分录不对: %+v", adjs2)
	}
	assertKegCostConserved(t, pool, keg2, 100000)

	// 3. 禁止直接篡改已结桶的 cost_cents / capacity_ml / finished_at，但允许改 note（含表单分钟精度提交）。
	kEdit, err := GetKeg(ctx, pool, keg1)
	if err != nil {
		t.Fatal(err)
	}
	kBadCost := kEdit
	kBadCost.CostCents = 99999
	if _, err := SaveKegResultFn(ctx, pool, kBadCost); err == nil {
		t.Fatal("已结桶直接改 cost_cents 应当被拒绝")
	}
	kBadCap := kEdit
	kBadCap.CapacityML = 30000
	if _, err := SaveKegResultFn(ctx, pool, kBadCap); err == nil {
		t.Fatal("已结桶直接改 capacity_ml 应当被拒绝")
	}
	kBadFin := kEdit
	shifted := kEdit.FinishedAt.Add(2 * time.Minute)
	kBadFin.FinishedAt = &shifted
	if _, err := SaveKegResultFn(ctx, pool, kBadFin); err == nil {
		t.Fatal("已结桶直接改 finished_at 应当被拒绝")
	}
	// 仅改 note（模拟 HTML datetime-local 截断秒数回传）：应成功并保持原精确 finished_at。
	formNote := url.Values{
		"id":          {strconv.FormatInt(keg1, 10)},
		"beer_id":     {strconv.FormatInt(beer1, 10)},
		"capacity_ml": {strconv.Itoa(kEdit.CapacityML)},
		"cost":        {kEdit.CostInput()},
		"placed_at":   {kEdit.PlacedInput()},
		"tapped_at":   {kEdit.TappedInput()},
		"finished_at": {kEdit.FinishedInput()},
		"note":        {"仅改备注允许通过"},
	}
	reqNote := httptest.NewRequest(http.MethodPost, "/admin/kegs", strings.NewReader(formNote.Encode()))
	reqNote.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recNote := httptest.NewRecorder()
	svc.KegSave(recNote, reqNote)
	if recNote.Code != http.StatusSeeOther {
		t.Fatalf("已结桶经表单仅改备注应成功 303，实际 %d: %s", recNote.Code, recNote.Body.String())
	}
	afterNote, err := GetKeg(ctx, pool, keg1)
	if err != nil {
		t.Fatal(err)
	}
	if afterNote.Note != "仅改备注允许通过" || !afterNote.FinishedAt.Equal(*kEdit.FinishedAt) {
		t.Fatalf("已结桶改备注后数据或结桶时间异常: note=%q fin=%v want=%v", afterNote.Note, afterNote.FinishedAt, kEdit.FinishedAt)
	}

	// 4. AdjustFinishedKegCost：已结桶走 manual_adjust + OpKegAdjust，未结桶/非法参数被拒绝。
	if err := AdjustFinishedKegCost(ctx, pool, keg1, 0, "零金额"); err == nil {
		t.Fatal("delta=0 应被拒绝")
	}
	if err := AdjustFinishedKegCost(ctx, pool, keg1, 5000, "   "); err == nil {
		t.Fatal("空备注应被拒绝")
	}
	if err := AdjustFinishedKegCost(ctx, pool, keg1, -200000, "扣成负数"); err == nil {
		t.Fatal("调账后负成本应被拒绝")
	}
	if err := AdjustFinishedKegCost(ctx, pool, keg1, 20000, "补录冷链运费"); err != nil {
		t.Fatalf("AdjustFinishedKegCost 失败: %v", err)
	}
	afterAdj, err := GetKeg(ctx, pool, keg1)
	if err != nil {
		t.Fatal(err)
	}
	if afterAdj.CostCents != 120000 {
		t.Fatalf("调账后成本应为 120000，实际 %d", afterAdj.CostCents)
	}
	if n := ledgerCount(t, pool, platform.OpKegAdjust); n != 1 {
		t.Fatalf("OpKegAdjust 流水应为 1 条，实际 %d", n)
	}
	assertKegCostConserved(t, pool, keg1, 120000)

	// 5. SaveKegResultFn 新建即开桶（ID == 0 && TappedAt != nil）应返回 OpTap 并触发 EventBeerTapped + EventScreenChanged。
	var mu sync.Mutex
	var gotTypes []event.EventType
	bus.Subscribe(func(ev event.Event) {
		mu.Lock()
		gotTypes = append(gotTypes, ev.Type)
		mu.Unlock()
	})
	beer3 := invSeedBeer(t, pool, "新建即开桶世涛")
	formNewTap := url.Values{
		"beer_id":     {strconv.FormatInt(beer3, 10)},
		"capacity_ml": {"20000"},
		"cost":        {"1100"},
		"tapped_at":   {time.Now().Format("2006-01-02T15:04")},
	}
	reqNewTap := httptest.NewRequest(http.MethodPost, "/admin/kegs", strings.NewReader(formNewTap.Encode()))
	reqNewTap.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recNewTap := httptest.NewRecorder()
	svc.KegSave(recNewTap, reqNewTap)
	if recNewTap.Code != http.StatusSeeOther {
		t.Fatalf("新建即开桶应成功 303，实际 %d: %s", recNewTap.Code, recNewTap.Body.String())
	}
	mu.Lock()
	var sawTapEv, sawScreenEv bool
	for _, et := range gotTypes {
		if et == event.EventBeerTapped {
			sawTapEv = true
		}
		if et == event.EventScreenChanged {
			sawScreenEv = true
		}
	}
	mu.Unlock()
	if !sawTapEv || !sawScreenEv {
		t.Fatalf("新建即开桶应发布 EventBeerTapped 与 EventScreenChanged，实际 %+v", gotTypes)
	}
	// 未结桶不能调用 AdjustFinishedKegCost。
	keg3 := invKegID(t, pool, beer3, true)
	if err := AdjustFinishedKegCost(ctx, pool, keg3, 5000, "未结桶尝试调账"); err == nil {
		t.Fatal("未结桶不应允许调用 AdjustFinishedKegCost")
	}

	// 无售出但有成本调账分录的已结桶也禁止物理删除（防 FK 报错）。
	beerEmptyFin := invSeedBeer(t, pool, "零卖出结桶禁删")
	if err := TapBeer(ctx, pool, beerEmptyFin, "09", 20000, 80000); err != nil {
		t.Fatal(err)
	}
	kegEmptyFin := invKegID(t, pool, beerEmptyFin, true)
	if _, err := UntapBeerResult(ctx, pool, beerEmptyFin); err != nil {
		t.Fatal(err)
	}
	if err := DeleteKeg(ctx, pool, kegEmptyFin); err == nil {
		t.Fatal("已有 keg_cost_adjustments 的已结桶不应允许删除")
	}
}

func assertKegCostConserved(t *testing.T, pool *pgxpool.Pool, kegID int64, wantTotalCost int) {
	t.Helper()
	ctx := context.Background()
	var pourCost, adjCost int64
	if err := pool.QueryRow(ctx, `select coalesce(sum(cost_cents), 0)::bigint from keg_pours where keg_id=$1 and voided_at is null`, kegID).Scan(&pourCost); err != nil {
		t.Fatalf("查 keg_pours 成本失败: %v", err)
	}
	if err := pool.QueryRow(ctx, `select coalesce(sum(delta_cost_cents), 0)::bigint from keg_cost_adjustments where keg_id=$1`, kegID).Scan(&adjCost); err != nil {
		t.Fatalf("查 keg_cost_adjustments 成本失败: %v", err)
	}
	if got := pourCost + adjCost; got != int64(wantTotalCost) {
		t.Fatalf("桶 #%d 成本不守恒: active_pours(%d) + adjustments(%d) = %d, want %d", kegID, pourCost, adjCost, got, wantTotalCost)
	}
}

func TestAddPourPromoAndVoidKegPoursConservation(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")

	beerID := invSeedBeer(t, pool, "畅饮退单测试 IPA")
	if err := TapBeer(ctx, pool, beerID, "03", 20000, 100000); err != nil {
		t.Fatal(err)
	}
	kegID := invKegID(t, pool, beerID, true)

	var orderID, payActive, payFinished int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('bar-2') returning id`).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, actor)
		values ($1, 0, 2, 'staff') returning id`, orderID).Scan(&payActive); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, actor)
		values ($1, 9000, 2, 'staff') returning id`, orderID).Scan(&payFinished); err != nil {
		t.Fatal(err)
	}

	// 1. 写入月卡 0 元出杯（promo_kind='pass', gross_cents=9600）+ 常规付费出杯（payFinished）。
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := LockKegsForOrderTx(ctx, tx, []int64{kegID})
	if err != nil {
		t.Fatal(err)
	}
	snap := snaps[kegID]
	if _, err := AddPourForOrderWithPromoTx(ctx, tx, kegID, 2, 660, 0, 9600, "invalid_kind", &payActive, &snap); err == nil {
		t.Fatal("非法 promo_kind 应当被拒绝")
	}
	if _, err := AddPourForOrderWithPromoTx(ctx, tx, kegID, 2, 660, 0, 9600, "pass", &payActive, &snap); err != nil {
		t.Fatalf("AddPourForOrderWithPromoTx(pass) 失败: %v", err)
	}
	if _, err := AddPourForOrderWithPromoTx(ctx, tx, kegID, 2, 1000, 9000, 10000, "discount", &payFinished, &snap); err != nil {
		t.Fatalf("AddPourForOrderWithPromoTx(discount) 失败: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	gotKeg, err := GetKeg(ctx, pool, kegID)
	if err != nil {
		t.Fatal(err)
	}
	if gotKeg.SoldCups != 4 || gotKeg.SoldML != 1660 || gotKeg.RevenueCents != 9000 ||
		gotKeg.PromoCups != 2 || gotKeg.PromoPoursML != 660 || gotKeg.PromoGrossCents != 9600 {
		t.Fatalf("含优惠出杯的 Keg 汇总不对: %+v", gotKeg)
	}

	// 2. 在售阶段冲正 payActive：仅标 voided_at，不写 void_adjust，Keg 汇总与 ListPours 立即剔除。
	txV1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n1, err := VoidKegPoursByPaymentTx(ctx, txV1, payActive)
	if err != nil || n1 != 1 {
		t.Fatalf("在售冲正应作废 1 条，实际 n=%d err=%v", n1, err)
	}
	// 幂等二次调用返回 0。
	n1Again, err := VoidKegPoursByPaymentTx(ctx, txV1, payActive)
	if err != nil || n1Again != 0 {
		t.Fatalf("幂等二次冲正应返回 0，实际 n=%d err=%v", n1Again, err)
	}
	if err := txV1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	afterV1, err := GetKeg(ctx, pool, kegID)
	if err != nil {
		t.Fatal(err)
	}
	if afterV1.SoldCups != 2 || afterV1.SoldML != 1000 || afterV1.PromoCups != 0 || afterV1.PromoPoursML != 0 {
		t.Fatalf("作废后 Keg 汇总未过滤 voided_at: %+v", afterV1)
	}
	poursV1, err := ListPours(ctx, pool, kegID)
	if err != nil || len(poursV1) != 1 || poursV1[0].PromoKind != "discount" || poursV1[0].GrossCents != 10000 {
		t.Fatalf("ListPours 应过滤 voided_at 并返回剩余记录: %+v err=%v", poursV1, err)
	}
	adjsBeforeFin, err := ListKegCostAdjustments(ctx, pool, kegID)
	if err != nil || len(adjsBeforeFin) != 0 {
		t.Fatalf("在售桶冲正不应写 keg_cost_adjustments，实际 %+v", adjsBeforeFin)
	}

	// 3. 结桶后再冲正 payFinished：写入正向 void_adjust=+5000 维持整桶成本守恒（100000）。
	if _, err := UntapBeerResult(ctx, pool, beerID); err != nil {
		t.Fatal(err)
	}
	assertKegCostConserved(t, pool, kegID, 100000)

	txV2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n2, err := VoidKegPoursByPaymentTx(ctx, txV2, payFinished)
	if err != nil || n2 != 1 {
		t.Fatalf("已结桶冲正应作废 1 条，实际 n=%d err=%v", n2, err)
	}
	if n2Again, err := VoidKegPoursByPaymentTx(ctx, txV2, payFinished); err != nil || n2Again != 0 {
		t.Fatalf("已结桶幂等冲正失败: n=%d err=%v", n2Again, err)
	}
	if err := txV2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertKegCostConserved(t, pool, kegID, 100000)

	adjsAfterVoid, err := ListKegCostAdjustments(ctx, pool, kegID)
	if err != nil {
		t.Fatal(err)
	}
	var sawVoidAdj bool
	for _, a := range adjsAfterVoid {
		if a.Kind == "void_adjust" && a.DeltaCostCents == 5000 {
			sawVoidAdj = true
		}
	}
	if !sawVoidAdj {
		t.Fatalf("已结桶冲正缺少 void_adjust=+5000 分录: %+v", adjsAfterVoid)
	}
}

func TestTapNumberTakeoverClearOnUntapAndArchiveHandlers(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	svc, _, _ := newTestService(t, pool)
	ctx := platform.WithActor(context.Background(), "boss")

	beerA := invSeedBeer(t, pool, "一号位原住民")
	beerB := invSeedBeer(t, pool, "一号位挑战者")

	if err := TapBeer(ctx, pool, beerA, "01", 20000, 100000); err != nil {
		t.Fatal(err)
	}
	// Beer A 在售占着 01，Beer B 抢占 01 必须被拒绝。
	if err := TapBeer(ctx, pool, beerB, "01", 20000, 100000); err == nil {
		t.Fatal("其他酒款在售占用号位 01 时应当拒绝")
	} else if msg, ok := platform.UserErrorMessage(err); !ok || !strings.Contains(msg, "在售占用") {
		t.Fatalf("应返回清晰 UserErr，实际 ok=%v err=%v", ok, err)
	}

	// Beer A 下架后 beers.no 被清空。
	if err := UntapBeer(ctx, pool, beerA); err != nil {
		t.Fatal(err)
	}
	gotA, err := catalog.GetBeer(ctx, pool, beerA)
	if err != nil {
		t.Fatal(err)
	}
	if gotA.No != "" || gotA.OnScreen {
		t.Fatalf("下架后 Beer A 号位应为空: no=%q on_screen=%v", gotA.No, gotA.OnScreen)
	}

	// 模拟历史遗留的下架酒 Beer A 仍占着号位 02，同时把 Beer B 先归档；
	// 当 Beer B 开桶到 02 时，应自动清空旧下架酒 Beer A 的号位并解除 Beer B 归档。
	if _, err := pool.Exec(ctx, `update beers set no='02', on_screen=false where id=$1`, beerA); err != nil {
		t.Fatal(err)
	}
	if err := catalog.ArchiveBeer(ctx, pool, beerB); err != nil {
		t.Fatal(err)
	}
	if err := TapBeer(ctx, pool, beerB, "02", 20000, 100000); err != nil {
		t.Fatalf("历史下架酒占着号位时应自动清退旧号位并开桶成功: %v", err)
	}
	gotAAfter, err := catalog.GetBeer(ctx, pool, beerA)
	if err != nil {
		t.Fatal(err)
	}
	gotBAfter, err := catalog.GetBeer(ctx, pool, beerB)
	if err != nil {
		t.Fatal(err)
	}
	if gotAAfter.No != "" {
		t.Fatalf("旧下架酒号位应被清空，实际 %q", gotAAfter.No)
	}
	if gotBAfter.No != "02" || !gotBAfter.OnScreen || gotBAfter.Archived() {
		t.Fatalf("新上架酒应拿到 02 号位、上屏并解除归档: %+v", gotBAfter)
	}

	// 测试 HTTP 归档/恢复归档与 BeerList ?archived=1 切换。
	reqArch := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/beers/%d/archive", beerA), nil)
	reqArch.SetPathValue("id", strconv.FormatInt(beerA, 10))
	recArch := httptest.NewRecorder()
	svc.ArchiveBeerHandler(recArch, reqArch)
	if recArch.Code != http.StatusSeeOther {
		t.Fatalf("ArchiveBeerHandler status = %d", recArch.Code)
	}
	recDefault := httptest.NewRecorder()
	svc.BeerList(recDefault, httptest.NewRequest(http.MethodGet, "/admin/beers", nil))
	if strings.Contains(recDefault.Body.String(), "一号位原住民") {
		t.Fatalf("默认酒单页应隐藏已归档酒款")
	}
	recWithArch := httptest.NewRecorder()
	svc.BeerList(recWithArch, httptest.NewRequest(http.MethodGet, "/admin/beers?archived=1", nil))
	if !strings.Contains(recWithArch.Body.String(), "一号位原住民") {
		t.Fatalf("?archived=1 酒单页应展示已归档酒款")
	}
	reqUnarch := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/beers/%d/unarchive", beerA), nil)
	reqUnarch.SetPathValue("id", strconv.FormatInt(beerA, 10))
	recUnarch := httptest.NewRecorder()
	svc.UnarchiveBeerHandler(recUnarch, reqUnarch)
	if recUnarch.Code != http.StatusSeeOther {
		t.Fatalf("UnarchiveBeerHandler status = %d", recUnarch.Code)
	}
	restoredA, err := catalog.GetBeer(ctx, pool, beerA)
	if err != nil || restoredA.Archived() {
		t.Fatalf("恢复归档后应为未归档状态: archived=%v err=%v", restoredA.Archived(), err)
	}
}

func TestRetailPaymentLinkOverflowAndVoid(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")

	itemA, _, err := SaveRetail(ctx, pool, RetailItem{
		Name: "精酿听装 A", Category: "罐装", PriceCents: 3500, CostCents: 1800, Stock: 10, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	itemB, _, err := SaveRetail(ctx, pool, RetailItem{
		Name: "小食坚果 B", Category: "小食", PriceCents: 2500, CostCents: 1000, Stock: 8, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var orderID, payID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('bar-3') returning id`).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into payments (order_id, amount_cents, items_count, actor)
		values ($1, 12000, 4, 'staff') returning id`, orderID).Scan(&payID); err != nil {
		t.Fatal(err)
	}

	// 1. int64 溢出保护：超大成本乘积不能静默回绕，应报 UserErr。
	hugeItem, _, err := SaveRetail(ctx, pool, RetailItem{
		Name: "天价礼盒", Category: "周边", PriceCents: 1000, CostCents: 1_000_000_000, Stock: 10, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	txOv, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SellRetailForPaymentTx(ctx, txOv, []RetailSaleLine{
		{Item: RetailItem{ID: hugeItem, Name: "天价礼盒", PriceCents: 1000}, Qty: 3},
	}, &payID, "溢出测试"); err == nil {
		t.Fatal("成本总和超过 MaxInt32 应报 UserErr")
	} else if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("应返回 UserErr，实际 %v", err)
	}
	_ = txOv.Rollback(ctx)

	// 2. 关联 payment_id 正常结账。
	txSale, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	saleID, err := SellRetailForPaymentTx(ctx, txSale, []RetailSaleLine{
		{Item: RetailItem{ID: itemA, Name: "精酿听装 A", PriceCents: 3500}, Qty: 2},
		{Item: RetailItem{ID: itemB, Name: "小食坚果 B", PriceCents: 2500}, Qty: 2},
	}, &payID, "POS 结账")
	if err != nil {
		t.Fatalf("SellRetailForPaymentTx 失败: %v", err)
	}
	if err := txSale.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var storedPayID *int64
	if err := pool.QueryRow(ctx, `select payment_id from retail_sales where id=$1`, saleID).Scan(&storedPayID); err != nil {
		t.Fatal(err)
	}
	if storedPayID == nil || *storedPayID != payID {
		t.Fatalf("retail_sales.payment_id = %v, want %d", storedPayID, payID)
	}
	statsBefore, err := RetailStatsSummary(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if statsBefore.TodayRev != 12000 || statsBefore.TodayCost != 5600 {
		t.Fatalf("冲正前零售汇总不对: %+v", statsBefore)
	}

	// 3. VoidRetailSaleByPaymentTx：置 voided_at、回补库存、写退货流水、RetailStatsSummary 剔除且幂等。
	txVoid, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := VoidRetailSaleByPaymentTx(ctx, txVoid, payID); err != nil {
		t.Fatalf("VoidRetailSaleByPaymentTx 失败: %v", err)
	}
	// 二次调用幂等，不重复加库存。
	if err := VoidRetailSaleByPaymentTx(ctx, txVoid, payID); err != nil {
		t.Fatalf("VoidRetailSaleByPaymentTx 二次幂等调用失败: %v", err)
	}
	if err := txVoid.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	gotA, err := GetRetail(ctx, pool, itemA)
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := GetRetail(ctx, pool, itemB)
	if err != nil {
		t.Fatal(err)
	}
	if gotA.Stock != 10 || gotB.Stock != 8 {
		t.Fatalf("冲正后库存未完整回补（或被重复回补）: A=%d(want 10) B=%d(want 8)", gotA.Stock, gotB.Stock)
	}
	movesA, err := ListMoves(ctx, pool, itemA, 5)
	if err != nil || len(movesA) == 0 || movesA[0].Delta != 2 || movesA[0].Reason != "退货" {
		t.Fatalf("A 应有 +2 退货流水，实际 %+v err=%v", movesA, err)
	}
	statsAfter, err := RetailStatsSummary(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if statsAfter.TodayRev != 0 || statsAfter.TodayCost != 0 || statsAfter.MonthRev != 0 || statsAfter.MonthCost != 0 {
		t.Fatalf("冲正后 RetailStatsSummary 应过滤 voided_at，实际 %+v", statsAfter)
	}
	_ = math.MaxInt32
}

func TestListKegsPageSQLParityWithGoSummary(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")

	// 构造覆盖全部 3 种状态 × 8 种判定 + 作废售出 + 畅饮出杯的样本集。
	now := time.Now().Truncate(time.Second)
	past := now.Add(-time.Hour)
	seedKeg := func(name string, cost int, tapped, finished *time.Time, pours []struct {
		cups, ml, amt, gross int
		promo                string
		voided               bool
	}) int64 {
		bID := invSeedBeer(t, pool, name)
		var kID int64
		if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, placed_at, tapped_at, finished_at)
			values ($1, 20000, $2, $3, $4, $5) returning id`, bID, cost, past, tapped, finished).Scan(&kID); err != nil {
			t.Fatal(err)
		}
		for _, p := range pours {
			var voidAt *time.Time
			if p.voided {
				voidAt = &now
			}
			if _, err := pool.Exec(ctx, `insert into keg_pours (keg_id, cups, ml, amount_cents, gross_cents, promo_kind, voided_at)
				values ($1,$2,$3,$4,$5,$6,$7)`, kID, p.cups, p.ml, p.amt, p.gross, p.promo, voidAt); err != nil {
				t.Fatal(err)
			}
		}
		return kID
	}

	type pourSpec = struct {
		cups, ml, amt, gross int
		promo                string
		voided               bool
	}
	seedKeg("已结达标", 100000, &past, &now, []pourSpec{
		{40, 16000, 230000, 230000, "", false},
		{5, 2000, 50000, 50000, "", true}, // 作废记录不得计入
	})
	seedKeg("已结未达标含畅饮", 100000, &past, &now, []pourSpec{
		{20, 10000, 150000, 150000, "", false},
		{10, 4000, 0, 60000, "free_flow", false},
	})
	seedKeg("已结刚好回本", 100000, &past, &now, []pourSpec{{20, 10000, 100000, 100000, "", false}})
	seedKeg("已结亏损", 100000, &past, &now, []pourSpec{{10, 5000, 60000, 60000, "", false}})
	seedKeg("已结无成本", 0, &past, &now, []pourSpec{{5, 2500, 30000, 30000, "", false}})
	seedKeg("在售达标", 100000, &past, nil, []pourSpec{{45, 16000, 250000, 250000, "", false}})
	seedKeg("在售盈利中", 100000, &past, nil, []pourSpec{{30, 11000, 140000, 140000, "", false}})
	seedKeg("在售回本中", 100000, &past, nil, []pourSpec{
		{10, 3300, 45000, 45000, "", false},
		{4, 1320, 0, 18000, "pass", false},
	})
	seedKeg("在售无成本", 0, &past, nil, []pourSpec{{2, 660, 9000, 9000, "", false}})
	seedKeg("待开有成本", 90000, nil, nil, nil)
	seedKeg("待开无成本", 0, nil, nil, nil)

	allKegs, err := ListKegs(ctx, pool, false)
	if err != nil {
		t.Fatal(err)
	}

	configs := []settings.PricingConfig{
		settings.DefaultPricingConfig(),
		{SellablePct: 85, MarginPct: 55},
	}
	statuses := []string{"all", "active", "finished", "untapped"}
	verdicts := []string{"all", "target_met", "below_target", "breakeven", "loss", "profitable", "recovering", "no_cost", "untapped"}

	for _, cfg := range configs {
		for _, st := range statuses {
			for _, vd := range verdicts {
				var wantKegs []Keg
				for _, k := range allKegs {
					switch st {
					case "active":
						if k.TappedAt == nil || k.FinishedAt != nil {
							continue
						}
					case "finished":
						if k.FinishedAt == nil {
							continue
						}
					case "untapped":
						if k.TappedAt != nil || k.FinishedAt != nil {
							continue
						}
					}
					if vd != "all" && k.EconomicsWithConfig(cfg).Verdict != vd {
						continue
					}
					wantKegs = append(wantKegs, k)
				}
				wantSum := SummarizeKegsWithConfig(wantKegs, cfg)

				res, err := ListKegsPage(ctx, pool, st, vd, cfg, 1, 50)
				if err != nil {
					t.Fatalf("ListKegsPage(%+v, %s, %s) 失败: %v", cfg, st, vd, err)
				}
				if !reflect.DeepEqual(res.Summary, wantSum) {
					t.Fatalf("SQL Summary 与 Go Summary 不一致 (%+v, %s, %s):\ngot:  %+v\nwant: %+v", cfg, st, vd, res.Summary, wantSum)
				}
				if len(res.Kegs) != len(wantKegs) {
					t.Fatalf("条目数不一致 (%s, %s): got=%d want=%d", st, vd, len(res.Kegs), len(wantKegs))
				}
				for i := range wantKegs {
					if res.Kegs[i].ID != wantKegs[i].ID {
						t.Fatalf("排序不一致 (%s, %s) idx=%d: got=%d want=%d", st, vd, i, res.Kegs[i].ID, wantKegs[i].ID)
					}
				}
			}
		}
	}

	// 验证真实 SQL 分页与页码越界钳位（共 11 桶，pageSize=3 -> 共 4 页，第 4 页 2 桶）。
	p2, err := ListKegsPage(ctx, pool, "all", "all", settings.DefaultPricingConfig(), 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	if p2.TotalCount != 11 || p2.TotalPages != 4 || p2.Page != 2 || len(p2.Kegs) != 3 {
		t.Fatalf("第 2 页分页结果不对: count=%d pages=%d page=%d len=%d", p2.TotalCount, p2.TotalPages, p2.Page, len(p2.Kegs))
	}
	if p2.Kegs[0].ID != allKegs[3].ID || p2.Kegs[2].ID != allKegs[5].ID {
		t.Fatalf("第 2 页偏移不对: got=[%d..%d] want=[%d..%d]", p2.Kegs[0].ID, p2.Kegs[2].ID, allKegs[3].ID, allKegs[5].ID)
	}
	pOverflow, err := ListKegsPage(ctx, pool, "all", "all", settings.DefaultPricingConfig(), 99, 3)
	if err != nil {
		t.Fatal(err)
	}
	if pOverflow.Page != 4 || len(pOverflow.Kegs) != 2 {
		t.Fatalf("越界页码应钳位到末页 4（2 条），实际 page=%d len=%d", pOverflow.Page, len(pOverflow.Kegs))
	}
}
