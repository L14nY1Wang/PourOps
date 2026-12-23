package catalog

import (
	"context"
	"strings"
	"testing"

	"pourops/internal/platform"
	"pourops/internal/testutil"
	"pourops/migrations"
)

func TestArchiveUnarchiveBeerAndTapNoUniqueness(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := platform.WithActor(context.Background(), "boss")

	beer1, err := SaveBeer(ctx, pool, Beer{
		No: "01", Brewery: "退市厂", Name: "老酒一号", Category: "IPA", OnScreen: false,
	})
	if err != nil {
		t.Fatalf("SaveBeer beer1 失败: %v", err)
	}

	// 同号位保存其他酒款应触发 beers_no_uidx 并映射为 UserErr。
	if _, err := SaveBeer(ctx, pool, Beer{
		No: "01", Brewery: "退市厂", Name: "撞号酒二号", Category: "IPA",
	}); err == nil {
		t.Fatal("重复非空号位 SaveBeer 应当被拒绝")
	} else if msg, ok := platform.UserErrorMessage(err); !ok || !strings.Contains(msg, "号位 01 已被其他酒款占用") {
		t.Fatalf("重复号位错误应为 UserErr，实际 ok=%v err=%v", ok, err)
	}

	// 插入一桶活跃在售桶：在售状态禁止归档。
	var kegID int64
	if err := pool.QueryRow(ctx, `insert into kegs (beer_id, capacity_ml, cost_cents, tapped_at)
		values ($1, 20000, 100000, now()) returning id`, beer1).Scan(&kegID); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveBeer(ctx, pool, beer1); err == nil {
		t.Fatal("存在活跃在售桶时不应允许归档")
	} else if _, ok := platform.UserErrorMessage(err); !ok {
		t.Fatalf("期望 UserErr，实际 %v", err)
	}

	// 结桶后但仍有未结账 POS 订单占用时，仍禁止归档。
	if _, err := pool.Exec(ctx, `update kegs set finished_at = now() where id=$1`, kegID); err != nil {
		t.Fatal(err)
	}
	var orderID int64
	if err := pool.QueryRow(ctx, `insert into orders (spot) values ('bar-1') returning id`).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into order_items (order_id, kind, ref_id, name, unit_cents, ml, qty)
		values ($1, 'beer', $2, '老酒一号', 4500, 330, 1)`, orderID, kegID); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveBeer(ctx, pool, beer1); err == nil {
		t.Fatal("仍有未结账 POS 订单占用时不应允许归档")
	}
	if _, err := pool.Exec(ctx, `delete from order_items where order_id=$1`, orderID); err != nil {
		t.Fatal(err)
	}

	// 无活跃桶且无未结账单的退市酒允许归档（即使已有历史酒桶无法物理删除）。
	if err := ArchiveBeer(ctx, pool, beer1); err != nil {
		t.Fatalf("ArchiveBeer 失败: %v", err)
	}
	got, err := GetBeer(ctx, pool, beer1)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Archived() || got.No != "" || got.OnScreen {
		t.Fatalf("归档后状态不对: archived=%v no=%q on_screen=%v", got.Archived(), got.No, got.OnScreen)
	}

	// 重复归档报错。
	if err := ArchiveBeer(ctx, pool, beer1); err == nil {
		t.Fatal("重复归档应当返回错误")
	}

	// 常规列表与大屏列表均过滤已归档酒款；IncludeArchived 列表应包含。
	beer2, err := SaveBeer(ctx, pool, Beer{
		No: "01", Brewery: "新酒厂", Name: "新酒接棒", Category: "拉格", OnScreen: false,
	})
	if err != nil {
		t.Fatalf("老酒归档释放 01 号位后新酒应能使用 01: %v", err)
	}
	activeList, err := ListBeers(ctx, pool, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(activeList) != 1 || activeList[0].ID != beer2 {
		t.Fatalf("ListBeers 默认应隐藏已归档酒款，实际 %+v", activeList)
	}
	screenList, err := ListScreenBeers(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(screenList) != 1 || screenList[0].ID != beer2 {
		t.Fatalf("ListScreenBeers 应过滤已归档酒款，实际 %+v", screenList)
	}
	allList, err := ListBeersIncludeArchived(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(allList) != 2 {
		t.Fatalf("ListBeersIncludeArchived 应返回 2 款酒，实际 %d", len(allList))
	}

	// 已归档酒款不允许直接 ToggleBeer 上屏。
	if _, err := ToggleBeer(ctx, pool, beer1); err == nil {
		t.Fatal("已归档酒款不允许 ToggleBeer 上屏")
	}

	// 恢复归档后重新回到常规列表，且未归档酒款不能再次 Unarchive。
	if err := UnarchiveBeer(ctx, pool, beer1); err != nil {
		t.Fatalf("UnarchiveBeer 失败: %v", err)
	}
	if err := UnarchiveBeer(ctx, pool, beer1); err == nil {
		t.Fatal("未归档酒款重复 UnarchiveBeer 应当报错")
	}
	afterRestore, err := ListBeers(ctx, pool, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterRestore) != 2 {
		t.Fatalf("恢复归档后 ListBeers 应返回 2 款，实际 %d", len(afterRestore))
	}
}
