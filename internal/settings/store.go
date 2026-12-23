package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/event"
	"pourops/internal/platform"
)

const (
	DefaultSellablePct     = 80
	DefaultMarginPct       = 50
	MinSellablePct         = 50
	MaxSellablePct         = 100
	MinMarginPct           = 10
	MaxMarginPct           = 85
	DefaultBarCount        = 3
	DefaultTableCount      = 4
	MinFixedSpots          = 0
	MaxFixedSpots          = 50
	DefaultPointsPerYuan   = 1
	DefaultPointsRedeem    = 100
	DefaultPointsMaxPct    = 50
	MaxPointsPerYuan       = 1000
	MaxPointsRedeemRate    = 100000
	MaxRechargePresetCount = 12
	MaxRechargePresetCents = 10_000_000
)

// RechargePreset 定义会员快捷充值档位（实充金额与赠送金额，均以分为单位）。
type RechargePreset struct {
	PayCents   int `json:"pay_cents"`
	BonusCents int `json:"bonus_cents"`
}

func (p RechargePreset) PayText() string    { return platform.PriceText(p.PayCents) }
func (p RechargePreset) BonusText() string  { return platform.PriceText(p.BonusCents) }
func (p RechargePreset) PayInput() string   { return platform.MoneyInput(p.PayCents) }
func (p RechargePreset) BonusInput() string { return platform.MoneyInput(p.BonusCents) }

// LoyaltyConfig 控制会员积分获取、积分抵现比例与快捷充值档位。
type LoyaltyConfig struct {
	PointsPerYuan    int
	PointsRedeemRate int // 多少积分抵 1 元（100 分）；0 表示关闭积分抵现
	PointsMaxPct     int // 单笔最多可用积分抵扣百分比（0-100）
	RechargePresets  []RechargePreset
}

func defaultRechargePresetsCopy() []RechargePreset {
	return []RechargePreset{
		{PayCents: 30000, BonusCents: 2000},
		{PayCents: 50000, BonusCents: 5000},
		{PayCents: 100000, BonusCents: 15000},
	}
}

func DefaultLoyaltyConfig() LoyaltyConfig {
	return LoyaltyConfig{
		PointsPerYuan:    DefaultPointsPerYuan,
		PointsRedeemRate: DefaultPointsRedeem,
		PointsMaxPct:     DefaultPointsMaxPct,
		RechargePresets:  defaultRechargePresetsCopy(),
	}
}

// Normalized 返回合法范围内且去重排序后的会员积分与充值参数。
// RechargePresets 为 nil 表示未配置，回退默认档位；非 nil 空切片表示门店显式清空快捷充值档位。
func (c LoyaltyConfig) Normalized() LoyaltyConfig {
	c.PointsPerYuan = platform.ClampRange(c.PointsPerYuan, 0, MaxPointsPerYuan)
	c.PointsRedeemRate = platform.ClampRange(c.PointsRedeemRate, 0, MaxPointsRedeemRate)
	c.PointsMaxPct = platform.ClampRange(c.PointsMaxPct, 0, 100)
	if c.RechargePresets == nil {
		c.RechargePresets = defaultRechargePresetsCopy()
		return c
	}
	clean := make([]RechargePreset, 0, min(len(c.RechargePresets), MaxRechargePresetCount))
	seen := make(map[[2]int]bool, len(c.RechargePresets))
	for _, p := range c.RechargePresets {
		if p.PayCents <= 0 || p.PayCents > MaxRechargePresetCents || p.BonusCents < 0 || p.BonusCents > MaxRechargePresetCents {
			continue
		}
		key := [2]int{p.PayCents, p.BonusCents}
		if seen[key] {
			continue
		}
		seen[key] = true
		clean = append(clean, p)
		if len(clean) >= MaxRechargePresetCount {
			break
		}
	}
	slices.SortFunc(clean, func(a, b RechargePreset) int {
		if a.PayCents != b.PayCents {
			return a.PayCents - b.PayCents
		}
		return a.BonusCents - b.BonusCents
	})
	c.RechargePresets = clean
	return c
}

// PricingConfig 控制桶装可售出酒率与目标毛利率（默认 80% / 50%）。
type PricingConfig struct {
	SellablePct int
	MarginPct   int
}

func DefaultPricingConfig() PricingConfig {
	return PricingConfig{
		SellablePct: DefaultSellablePct,
		MarginPct:   DefaultMarginPct,
	}
}

// Normalized 返回钳位到合法范围的核算配置。
func (c PricingConfig) Normalized() PricingConfig {
	if c.SellablePct <= 0 {
		c.SellablePct = DefaultSellablePct
	} else {
		c.SellablePct = platform.ClampRange(c.SellablePct, MinSellablePct, MaxSellablePct)
	}
	if c.MarginPct <= 0 {
		c.MarginPct = DefaultMarginPct
	} else {
		c.MarginPct = platform.ClampRange(c.MarginPct, MinMarginPct, MaxMarginPct)
	}
	return c
}

// StoreSettings 保存运营参数、点餐台固定台位数量、酒款分类、会员积分配置与 Webhook 出站通知设置。
type StoreSettings struct {
	Brand              string
	DefaultSellablePct int
	DefaultMarginPct   int
	BarCount           int
	TableCount         int
	BeerCategories     []string
	WebhookURL         string
	WebhookSecret      string
	WebhookEvents      []string
	Loyalty            LoyaltyConfig
}

func (s StoreSettings) Pricing() PricingConfig {
	return PricingConfig{
		SellablePct: s.DefaultSellablePct,
		MarginPct:   s.DefaultMarginPct,
	}.Normalized()
}

// SpotsShrinkChecker 在同一数据库事务内校验并清理超编的固定台位（由 pos 领域注入，避免 settings 越界直操订单表）。
type SpotsShrinkChecker func(ctx context.Context, tx pgx.Tx, maxBar, maxTable int) error

// SettingsStore 在进程内存缓存当前门店参数，并同步持久化到 Postgres store_settings 表。
type SettingsStore struct {
	pool          *pgxpool.Pool
	defaultBrand  string
	shrinkChecker SpotsShrinkChecker

	writeMu sync.Mutex
	mu      sync.RWMutex
	cur     StoreSettings
}

// SetSpotsShrinkChecker 注入由 POS 领域实现的固定台位缩容校验与清理回调。
func (s *SettingsStore) SetSpotsShrinkChecker(fn SpotsShrinkChecker) {
	s.writeMu.Lock()
	s.shrinkChecker = fn
	s.writeMu.Unlock()
}

func defaultCategoriesCopy() []string {
	return slices.Clone(platform.DefaultBeerCategories)
}

func NewSettingsStore(pool *pgxpool.Pool, defaultBrand string) *SettingsStore {
	if strings.TrimSpace(defaultBrand) == "" {
		defaultBrand = "PourOps"
	}
	return &SettingsStore{
		pool:         pool,
		defaultBrand: defaultBrand,
		cur: StoreSettings{
			Brand:              defaultBrand,
			DefaultSellablePct: DefaultSellablePct,
			DefaultMarginPct:   DefaultMarginPct,
			BarCount:           DefaultBarCount,
			TableCount:         DefaultTableCount,
			BeerCategories:     defaultCategoriesCopy(),
			WebhookEvents:      []string{},
			Loyalty:            DefaultLoyaltyConfig(),
		},
	}
}

func (s *SettingsStore) Refresh(ctx context.Context) error {
	base := StoreSettings{
		Brand:              s.defaultBrand,
		DefaultSellablePct: DefaultSellablePct,
		DefaultMarginPct:   DefaultMarginPct,
		BarCount:           DefaultBarCount,
		TableCount:         DefaultTableCount,
		BeerCategories:     defaultCategoriesCopy(),
		WebhookEvents:      []string{},
		Loyalty:            DefaultLoyaltyConfig(),
	}
	if s.pool == nil {
		s.mu.Lock()
		s.cur = base
		s.mu.Unlock()
		return nil
	}

	rows, err := s.pool.Query(ctx, `select key, value from store_settings`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		switch k {
		case "brand":
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				base.Brand = trimmed
			}
		case "default_sellable_pct":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= MinSellablePct && n <= MaxSellablePct {
				base.DefaultSellablePct = n
			}
		case "default_margin_pct":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= MinMarginPct && n <= MaxMarginPct {
				base.DefaultMarginPct = n
			}
		case "bar_count":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= MinFixedSpots && n <= MaxFixedSpots {
				base.BarCount = n
			}
		case "table_count":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= MinFixedSpots && n <= MaxFixedSpots {
				base.TableCount = n
			}
		case "beer_categories":
			var raw []string
			if err := json.Unmarshal([]byte(v), &raw); err == nil {
				if clean, normErr := platform.NormalizeBeerCategories(raw); normErr == nil {
					base.BeerCategories = clean
				}
			}
		case "webhook_url":
			base.WebhookURL = strings.TrimSpace(v)
		case "webhook_secret":
			base.WebhookSecret = v
		case "webhook_events":
			var clean []string
			seen := make(map[string]bool)
			for _, item := range strings.Split(v, ",") {
				item = strings.TrimSpace(item)
				if event.ValidWebhookEvent(item) && !seen[item] {
					seen[item] = true
					clean = append(clean, item)
				}
			}
			base.WebhookEvents = clean
		case "loyalty_points_per_yuan":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 && n <= MaxPointsPerYuan {
				base.Loyalty.PointsPerYuan = n
			}
		case "loyalty_points_redeem_rate":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 && n <= MaxPointsRedeemRate {
				base.Loyalty.PointsRedeemRate = n
			}
		case "loyalty_points_max_pct":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 && n <= 100 {
				base.Loyalty.PointsMaxPct = n
			}
		case "loyalty_recharge_presets":
			var presets []RechargePreset
			if err := json.Unmarshal([]byte(v), &presets); err == nil {
				if presets == nil {
					presets = []RechargePreset{}
				}
				base.Loyalty.RechargePresets = presets
			}
		}
	}
	base.Loyalty = base.Loyalty.Normalized()
	if err := rows.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	s.cur = base
	s.mu.Unlock()
	return nil
}

func (s *SettingsStore) Get() StoreSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.cur
	cp.WebhookEvents = slices.Clone(s.cur.WebhookEvents)
	if len(s.cur.BeerCategories) > 0 {
		cp.BeerCategories = slices.Clone(s.cur.BeerCategories)
	} else {
		cp.BeerCategories = defaultCategoriesCopy()
	}
	cp.Loyalty.RechargePresets = slices.Clone(s.cur.Loyalty.RechargePresets)
	return cp
}

func (s *SettingsStore) Loyalty() LoyaltyConfig {
	return s.Get().Loyalty
}

func (s *SettingsStore) SaveLoyalty(ctx context.Context, cfg LoyaltyConfig) (LoyaltyConfig, error) {
	if cfg.PointsPerYuan < 0 || cfg.PointsPerYuan > MaxPointsPerYuan {
		return LoyaltyConfig{}, platform.UserErrf("每元攒积分需在 0 到 %d 之间", MaxPointsPerYuan)
	}
	if cfg.PointsRedeemRate < 0 || cfg.PointsRedeemRate > MaxPointsRedeemRate {
		return LoyaltyConfig{}, platform.UserErrf("抵现积分汇率需在 0 到 %d 之间", MaxPointsRedeemRate)
	}
	if cfg.PointsMaxPct < 0 || cfg.PointsMaxPct > 100 {
		return LoyaltyConfig{}, platform.UserErr("单笔积分最高抵扣比例需在 0% 到 100% 之间")
	}
	if len(cfg.RechargePresets) > MaxRechargePresetCount {
		return LoyaltyConfig{}, platform.UserErrf("快捷充值档位最多设置 %d 个", MaxRechargePresetCount)
	}
	for _, p := range cfg.RechargePresets {
		if p.PayCents <= 0 || p.PayCents > MaxRechargePresetCents {
			return LoyaltyConfig{}, platform.UserErr("充值档位的实充金额需在 ¥0.01 到 ¥100,000 之间")
		}
		if p.BonusCents < 0 || p.BonusCents > MaxRechargePresetCents {
			return LoyaltyConfig{}, platform.UserErr("充值档位的赠金需在 0 到 ¥100,000 之间")
		}
	}
	norm := cfg.Normalized()
	rawPresets, err := json.Marshal(norm.RechargePresets)
	if err != nil {
		return LoyaltyConfig{}, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	detail := fmt.Sprintf("每元 %d 积分 · 抵现汇率 %d · 最高抵扣 %d%% · %d 个充值档位",
		norm.PointsPerYuan, norm.PointsRedeemRate, norm.PointsMaxPct, len(norm.RechargePresets))
	if err := s.upsertPairsAudit(ctx, map[string]string{
		"loyalty_points_per_yuan":    strconv.Itoa(norm.PointsPerYuan),
		"loyalty_points_redeem_rate": strconv.Itoa(norm.PointsRedeemRate),
		"loyalty_points_max_pct":     strconv.Itoa(norm.PointsMaxPct),
		"loyalty_recharge_presets":   string(rawPresets),
	}, "系统设置 · 会员积分与充值", detail); err != nil {
		return LoyaltyConfig{}, err
	}

	s.mu.Lock()
	s.cur.Loyalty = norm
	s.cur.Loyalty.RechargePresets = slices.Clone(norm.RechargePresets)
	s.mu.Unlock()
	return s.Loyalty(), nil
}

func (s *SettingsStore) Pricing() PricingConfig {
	return s.Get().Pricing()
}

func (s *SettingsStore) Brand() string {
	return s.Get().Brand
}

func (s *SettingsStore) BeerCategories() []string {
	return s.Get().BeerCategories
}

func (s *SettingsStore) BeerCategoryOptions() []platform.Option {
	return platform.CategoryOptions(s.BeerCategories())
}

// WebhookConfig 实现 event.WebhookConfigProvider 接口。
func (s *SettingsStore) WebhookConfig() event.WebhookConfig {
	cfg := s.Get()
	return event.WebhookConfig{
		Brand:  cfg.Brand,
		URL:    cfg.WebhookURL,
		Secret: cfg.WebhookSecret,
		Events: cfg.WebhookEvents,
	}
}

func (s *SettingsStore) upsertPairsAudit(ctx context.Context, pairs map[string]string, subject, detail string) error {
	if s.pool == nil {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	keys := make([]string, 0, len(pairs))
	for k := range pairs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if _, err := tx.Exec(ctx, `
			insert into store_settings (key, value, updated_at)
			values ($1, $2, now())
			on conflict (key) do update set value = excluded.value, updated_at = now()`, k, pairs[k]); err != nil {
			return err
		}
	}
	if detail != "" {
		if err := platform.LogOperation(ctx, tx, platform.OpSettingsUpdate, subject, detail); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func sanitizeWebhookAuditURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "未配置"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid-url>"
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	return u.Scheme + "://" + u.Host + p
}

func (s *SettingsStore) normalizeGeneral(rawBrand string, sellablePct, marginPct int) (string, int, int, error) {
	brand := strings.TrimSpace(rawBrand)
	if brand == "" {
		brand = s.defaultBrand
	}
	if len([]rune(brand)) > 48 {
		return "", 0, 0, platform.UserErr("门店名称最多 48 个字符")
	}
	if sellablePct < MinSellablePct || sellablePct > MaxSellablePct {
		return "", 0, 0, platform.UserErrf("默认可售比例需在 %d%% 到 %d%% 之间", MinSellablePct, MaxSellablePct)
	}
	if marginPct < MinMarginPct || marginPct > MaxMarginPct {
		return "", 0, 0, platform.UserErrf("默认目标毛利率需在 %d%% 到 %d%% 之间", MinMarginPct, MaxMarginPct)
	}
	return brand, sellablePct, marginPct, nil
}

func normalizeWebhook(rawURL, rawSecret string, rawEvents []string) (string, string, []string, error) {
	urlStr := strings.TrimSpace(rawURL)
	if err := event.ValidateWebhookURL(urlStr); err != nil {
		return "", "", nil, err
	}
	secret := strings.TrimSpace(rawSecret)
	if len(secret) > 256 {
		return "", "", nil, platform.UserErr("签名密钥过长（最多 256 字符）")
	}
	cleanEvents := make([]string, 0, len(rawEvents))
	seen := make(map[string]bool)
	for _, ev := range rawEvents {
		ev = strings.TrimSpace(ev)
		if ev == "" {
			continue
		}
		if !event.ValidWebhookEvent(ev) {
			return "", "", nil, platform.UserErrf("不支持的 Webhook 事件类型：%s", ev)
		}
		if !seen[ev] {
			seen[ev] = true
			cleanEvents = append(cleanEvents, ev)
		}
	}
	return urlStr, secret, cleanEvents, nil
}

// SaveGeneral 仅更新门店名称与桶装默认核算参数，不影响酒款分类和 Webhook 配置。
func (s *SettingsStore) SaveGeneral(ctx context.Context, rawBrand string, sellablePct, marginPct int) (StoreSettings, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	brand, sellable, margin, err := s.normalizeGeneral(rawBrand, sellablePct, marginPct)
	if err != nil {
		return StoreSettings{}, err
	}
	detail := fmt.Sprintf("品牌 %s · 可售 %d%% · 目标毛利 %d%%", brand, sellable, margin)
	if err := s.upsertPairsAudit(ctx, map[string]string{
		"brand":                brand,
		"default_sellable_pct": strconv.Itoa(sellable),
		"default_margin_pct":   strconv.Itoa(margin),
	}, "系统设置 · 门店与核算", detail); err != nil {
		return StoreSettings{}, err
	}

	s.mu.Lock()
	s.cur.Brand = brand
	s.cur.DefaultSellablePct = sellable
	s.cur.DefaultMarginPct = margin
	s.mu.Unlock()
	return s.Get(), nil
}

// SaveSpots 仅更新点餐台固定吧台与小桌数量；调小前检查超编台位是否存在未结商品或付款。
func (s *SettingsStore) SaveSpots(ctx context.Context, barCount, tableCount int) (StoreSettings, error) {
	if barCount < MinFixedSpots || barCount > MaxFixedSpots {
		return StoreSettings{}, platform.UserErrf("吧台数量需在 %d 到 %d 之间", MinFixedSpots, MaxFixedSpots)
	}
	if tableCount < MinFixedSpots || tableCount > MaxFixedSpots {
		return StoreSettings{}, platform.UserErrf("小桌数量需在 %d 到 %d 之间", MinFixedSpots, MaxFixedSpots)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.pool != nil {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return StoreSettings{}, err
		}
		defer tx.Rollback(ctx)

		// 确保配置行存在并按固定顺序锁表：store_settings -> orders，与 POS EnsureOrder 同序防死锁。
		if _, err := tx.Exec(ctx, `
			insert into store_settings (key, value, updated_at)
			values ('bar_count', '3', now()), ('table_count', '4', now())
			on conflict (key) do nothing`); err != nil {
			return StoreSettings{}, err
		}
		krows, err := tx.Query(ctx, `select key from store_settings where key in ('bar_count', 'table_count') order by key for update`)
		if err != nil {
			return StoreSettings{}, err
		}
		for krows.Next() {
		}
		krows.Close()
		if err := krows.Err(); err != nil {
			return StoreSettings{}, err
		}

		if s.shrinkChecker != nil {
			if err := s.shrinkChecker(ctx, tx, barCount, tableCount); err != nil {
				return StoreSettings{}, err
			}
		} else {
			if err := defaultShrinkFixedSpotsTx(ctx, tx, barCount, tableCount); err != nil {
				return StoreSettings{}, err
			}
		}

		for _, kv := range [2][2]string{
			{"bar_count", strconv.Itoa(barCount)},
			{"table_count", strconv.Itoa(tableCount)},
		} {
			if _, err := tx.Exec(ctx, `
				insert into store_settings (key, value, updated_at)
				values ($1, $2, now())
				on conflict (key) do update set value = excluded.value, updated_at = now()`, kv[0], kv[1]); err != nil {
				return StoreSettings{}, err
			}
		}
		if err := platform.LogOperation(ctx, tx, platform.OpSettingsUpdate, "系统设置 · 台位数量",
			fmt.Sprintf("吧台 %d 位 · 小桌 %d 桌", barCount, tableCount)); err != nil {
			return StoreSettings{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return StoreSettings{}, err
		}
	}

	s.mu.Lock()
	s.cur.BarCount = barCount
	s.cur.TableCount = tableCount
	s.mu.Unlock()
	return s.Get(), nil
}

// defaultShrinkFixedSpotsTx 作为未注入 POS 回调时的兜底实现（供 settings 独立单测兼容）：
// 阻止缩容存在活跃未过期畅饮、未结消费或已绑定会员的台位，对已过期且无未付项的畅饮单自动关单而非硬删。
func defaultShrinkFixedSpotsTx(ctx context.Context, tx pgx.Tx, barCount, tableCount int) error {
	type openSpotOrder struct {
		id       int64
		spot     string
		memberID *int64
	}
	orows, err := tx.Query(ctx, `select id, spot, member_id from orders where closed_at is null and (spot like 'bar-%' or spot like 'table-%') order by id for update`)
	if err != nil {
		return err
	}
	var opens []openSpotOrder
	for orows.Next() {
		var o openSpotOrder
		if err := orows.Scan(&o.id, &o.spot, &o.memberID); err != nil {
			orows.Close()
			return err
		}
		opens = append(opens, o)
	}
	orows.Close()
	if err := orows.Err(); err != nil {
		return err
	}

	now := time.Now()
	for _, o := range opens {
		kind, num, ok := strings.Cut(o.spot, "-")
		n, convErr := strconv.Atoi(num)
		if !ok || convErr != nil || n < 1 || o.spot != kind+"-"+strconv.Itoa(n) {
			continue
		}
		if (kind == "bar" && n > barCount) || (kind == "table" && n > tableCount) {
			label := "小桌"
			if kind == "bar" {
				label = "吧台"
			}

			var ffID int64
			var ffExpiresAt time.Time
			ffErr := tx.QueryRow(ctx, `select id, expires_at from order_free_flows
				where order_id=$1 and status='active' order by id desc limit 1 for update`, o.id).Scan(&ffID, &ffExpiresAt)
			if ffErr == nil {
				if now.Before(ffExpiresAt) {
					return platform.UserErrf("%s %d 还有进行中的畅饮账单，请先结束畅饮再调小数量", label, n)
				}
				var unpaidCnt int
				if err := tx.QueryRow(ctx, `select count(*)::int from order_items where order_id=$1 and paid_at is null`, o.id).Scan(&unpaidCnt); err != nil {
					return err
				}
				if unpaidCnt > 0 {
					return platform.UserErrf("%s %d 还有未结账单，请先结清再调小数量", label, n)
				}
				if _, err := tx.Exec(ctx, `update order_free_flows set status='ended', ended_at=expires_at where id=$1`, ffID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `update orders set closed_at=$2 where id=$1 and closed_at is null`, o.id, now); err != nil {
					return err
				}
				continue
			} else if !errors.Is(ffErr, pgx.ErrNoRows) {
				return ffErr
			}

			var busy bool
			if err := tx.QueryRow(ctx, `select exists(select 1 from order_items where order_id=$1)
				or exists(select 1 from payments where order_id=$1)
				or exists(select 1 from order_free_flows where order_id=$1)`, o.id).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return platform.UserErrf("%s %d 还有未结账单，请先结清再调小数量", label, n)
			}
			if o.memberID != nil {
				return platform.UserErrf("%s %d 已绑定会员，请先处理该台位再调小数量", label, n)
			}
			if _, err := tx.Exec(ctx, `delete from orders where id=$1`, o.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// SaveWebhook 仅更新 Webhook 接收地址、签名密钥与订阅事件，不影响门店基础与核算参数。
func (s *SettingsStore) SaveWebhook(ctx context.Context, rawURL, rawSecret string, clearSecret bool, rawEvents []string) (StoreSettings, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	effectiveSecret := s.cur.WebhookSecret
	s.mu.RUnlock()
	if clearSecret {
		effectiveSecret = ""
	} else if trimmed := strings.TrimSpace(rawSecret); trimmed != "" {
		effectiveSecret = trimmed
	}

	urlStr, secret, cleanEvents, err := normalizeWebhook(rawURL, effectiveSecret, rawEvents)
	if err != nil {
		return StoreSettings{}, err
	}
	secretAction := "保留密钥"
	if clearSecret {
		secretAction = "清空密钥"
	} else if strings.TrimSpace(rawSecret) != "" {
		secretAction = "更新密钥"
	}
	detail := fmt.Sprintf("目标 %s · %s · %d 项事件", sanitizeWebhookAuditURL(urlStr), secretAction, len(cleanEvents))
	if err := s.upsertPairsAudit(ctx, map[string]string{
		"webhook_url":    urlStr,
		"webhook_secret": secret,
		"webhook_events": strings.Join(cleanEvents, ","),
	}, "系统设置 · Webhook", detail); err != nil {
		return StoreSettings{}, err
	}

	s.mu.Lock()
	s.cur.WebhookURL = urlStr
	s.cur.WebhookSecret = secret
	s.cur.WebhookEvents = slices.Clone(cleanEvents)
	s.mu.Unlock()
	return s.Get(), nil
}

func (s *SettingsStore) saveCategoriesLocked(ctx context.Context, next []string, auditDetail string) ([]string, error) {
	clean, err := platform.NormalizeBeerCategories(next)
	if err != nil {
		return nil, err
	}
	catsJSON, err := json.Marshal(clean)
	if err != nil {
		return nil, err
	}
	if err := s.upsertPairsAudit(ctx, map[string]string{
		"beer_categories": string(catsJSON),
	}, "系统设置 · 酒款分类", auditDetail); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cur.BeerCategories = slices.Clone(clean)
	s.mu.Unlock()
	return slices.Clone(clean), nil
}

// AddBeerCategory 向当前酒款分类列表追加一个自定义分类（大小写不敏感查重）并持久化。
func (s *SettingsStore) AddBeerCategory(ctx context.Context, rawName string) ([]string, error) {
	name, err := platform.ValidateBeerCategoryName(rawName)
	if err != nil {
		return nil, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	cur := s.BeerCategories()
	for _, c := range cur {
		if strings.EqualFold(c, name) {
			return nil, platform.UserErrf("分类「%s」已存在", c)
		}
	}
	if len(cur) >= platform.MaxBeerCategories {
		return nil, platform.UserErrf("酒款分类最多 %d 个", platform.MaxBeerCategories)
	}
	return s.saveCategoriesLocked(ctx, append(cur, name), fmt.Sprintf("新增分类「%s」", name))
}

// DeleteBeerCategory 从当前预设列表删除指定酒款分类；至少保留 1 个。
func (s *SettingsStore) DeleteBeerCategory(ctx context.Context, rawName string) ([]string, error) {
	target := strings.TrimSpace(rawName)
	if target == "" {
		return nil, platform.UserErr("请指定要删除的分类")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	cur := s.BeerCategories()
	next := make([]string, 0, len(cur))
	found := false
	matched := target
	for _, c := range cur {
		if strings.EqualFold(c, target) {
			found = true
			matched = c
			continue
		}
		next = append(next, c)
	}
	if !found {
		return nil, platform.UserErrf("找不到分类「%s」", target)
	}
	if len(next) == 0 {
		return nil, platform.UserErr("至少保留 1 个酒款分类")
	}
	return s.saveCategoriesLocked(ctx, next, fmt.Sprintf("移除分类「%s」", matched))
}

// ResetBeerCategories 将门店酒款分类恢复为系统默认分类列表。
func (s *SettingsStore) ResetBeerCategories(ctx context.Context) ([]string, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.saveCategoriesLocked(ctx, platform.DefaultBeerCategories, "恢复默认酒款分类")
}
