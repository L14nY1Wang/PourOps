package catalog

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

const (
	DefaultCapacityML     = 20000
	ImportMaxBytes        = 5 << 20  // 5 MiB CSV / catalog.json 单文件上限
	ImportArchiveMaxBytes = 50 << 20 // 50 MiB 压缩包上传上限
	ImportMaxRows         = 2000     // 单次导入最多 2000 款
)

// CatalogBeer 是门店自己的历史酒单主档，与在售/库存的 beers 表解耦。
type CatalogBeer struct {
	ID         int64
	Brewery    string
	Name       string
	Style      string
	Category   string
	ABV        *float64
	IBU        *int
	UT         *float64
	UTCount    *int
	Tags       []string
	PosterURL  string
	CapacityML int
	CostCents  int
	Price150   int
	Price330   int
	Price500   int
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func (c CatalogBeer) ABVInput() string      { return platform.NumText(c.ABV, 1) }
func (c CatalogBeer) IBUInput() string      { return platform.NumText(c.IBU, 0) }
func (c CatalogBeer) UTInput() string       { return platform.NumText(c.UT, 2) }
func (c CatalogBeer) UTCountInput() string  { return platform.NumText(c.UTCount, 0) }
func (c CatalogBeer) TagsText() string      { return strings.Join(c.Tags, "、") }
func (c CatalogBeer) CategoryName() string  { return platform.CategoryLabel(c.Category) }
func (c CatalogBeer) CostInput() string     { return platform.MoneyInput(c.CostCents) }
func (c CatalogBeer) Price150Input() string { return platform.MoneyInput(c.Price150) }
func (c CatalogBeer) Price330Input() string { return platform.MoneyInput(c.Price330) }
func (c CatalogBeer) Price500Input() string { return platform.MoneyInput(c.Price500) }

const catalogCols = `id, brewery, name, style, category, abv, ibu, ut_rating, ut_count,
	tags, poster_url, capacity_ml, cost_cents, price_150, price_330, price_500,
	created_at, updated_at`

func scanCatalogBeer(row pgx.Row) (CatalogBeer, error) {
	var c CatalogBeer
	err := row.Scan(
		&c.ID, &c.Brewery, &c.Name, &c.Style, &c.Category,
		&c.ABV, &c.IBU, &c.UT, &c.UTCount, &c.Tags, &c.PosterURL,
		&c.CapacityML, &c.CostCents, &c.Price150, &c.Price330, &c.Price500,
		&c.CreatedAt, &c.UpdatedAt,
	)
	return c, err
}

func ListCatalogBeers(ctx context.Context, pool *pgxpool.Pool, q, cat string) ([]CatalogBeer, error) {
	q = strings.TrimSpace(q)
	cat = strings.TrimSpace(cat)
	rows, err := pool.Query(ctx, `select `+catalogCols+`
		from beer_catalog
		where ($1 = ''
			or strpos(lower(name), lower($1)) > 0
			or strpos(lower(brewery), lower($1)) > 0
			or strpos(lower(brewery || ' ' || name), lower($1)) > 0
			or strpos(lower(style), lower($1)) > 0
			or strpos(lower(array_to_string(tags, ' ')), lower($1)) > 0)
		  and ($2 = '' or category = $2)
		order by updated_at desc, id desc`, q, cat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []CatalogBeer
	for rows.Next() {
		c, err := scanCatalogBeer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func CountCatalogBeers(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `select count(*)::int from beer_catalog`).Scan(&n)
	return n, err
}

func GetCatalogBeer(ctx context.Context, pool *pgxpool.Pool, id int64) (CatalogBeer, error) {
	return scanCatalogBeer(pool.QueryRow(ctx, `select `+catalogCols+` from beer_catalog where id=$1`, id))
}

// DeleteCatalogBeer 删除一条历史酒单档案并记录营运流水，返回其原本地/远程酒标路径以便提交后清理孤儿图片。
func DeleteCatalogBeer(ctx context.Context, pool *pgxpool.Pool, id int64) (string, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var brewery, name, posterURL string
	err = tx.QueryRow(ctx, `select brewery, name, poster_url from beer_catalog where id=$1 for update`, id).
		Scan(&brewery, &name, &posterURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", platform.UserErr("历史酒款不存在")
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `delete from beer_catalog where id=$1`, id); err != nil {
		return "", err
	}
	if err := platform.LogOperation(ctx, tx, platform.OpStock, platform.BeerSubject(brewery, name), "删除历史酒单记录"); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return strings.TrimSpace(posterURL), nil
}

// PrepareCatalogBeerWithCategories 统一裁剪文本、校验文字长度与数值字段、补全分类与容量；
// 是 CSV/JSON/ZIP 导入与后台保存历史酒款的共同入口，任何路径都不能绕过这里的校验。
func PrepareCatalogBeerWithCategories(c CatalogBeer, allowed []string, extraAllowed ...string) (CatalogBeer, error) {
	c.Brewery = strings.TrimSpace(c.Brewery)
	c.Name = strings.TrimSpace(c.Name)
	c.Style = strings.TrimSpace(c.Style)
	c.PosterURL = strings.TrimSpace(c.PosterURL)
	if err := platform.ValidateBeerTexts(c.Brewery, c.Name, c.Style, c.Category, c.PosterURL, c.Tags); err != nil {
		return c, err
	}
	cat, err := platform.ValidateBeerFieldsWithCategories(c.Name, c.Category, c.PosterURL, c.ABV, c.UT, c.IBU, c.UTCount, c.Price150, c.Price330, c.Price500, 0, allowed, extraAllowed...)
	if err != nil {
		return c, err
	}
	if cat == "" {
		cat = platform.InferCategory(c.Style, allowed)
	}
	c.Category = cat
	if c.CapacityML <= 0 {
		c.CapacityML = DefaultCapacityML
	}
	if c.CostCents < 0 {
		return c, platform.UserErr("金额不能为负")
	}
	if c.Tags == nil {
		c.Tags = []string{}
	}
	return c, nil
}

func mapCatalogSaveErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return platform.UserErr("历史酒单里已有相同「厂牌 + 酒名」的记录，请直接编辑原记录")
	}
	return err
}

func SaveCatalogBeer(ctx context.Context, pool *pgxpool.Pool, c CatalogBeer) (int64, error) {
	return SaveCatalogBeerWithCategories(ctx, pool, c, platform.DefaultBeerCategories)
}

func SaveCatalogBeerWithCategories(ctx context.Context, pool *pgxpool.Pool, c CatalogBeer, allowed []string, extraAllowed ...string) (int64, error) {
	c, err := PrepareCatalogBeerWithCategories(c, allowed, extraAllowed...)
	if err != nil {
		return 0, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err := LockPosterURLTx(ctx, tx, c.PosterURL); err != nil {
		return 0, err
	}
	if c.ID == 0 {
		err := tx.QueryRow(ctx, `insert into beer_catalog
			(brewery, name, style, category, abv, ibu, ut_rating, ut_count,
			 tags, poster_url, capacity_ml, cost_cents, price_150, price_330, price_500)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) returning id`,
			c.Brewery, c.Name, c.Style, c.Category, c.ABV, c.IBU, c.UT, c.UTCount,
			c.Tags, c.PosterURL, c.CapacityML, c.CostCents, c.Price150, c.Price330, c.Price500,
		).Scan(&c.ID)
		if err != nil {
			return 0, mapCatalogSaveErr(err)
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return c.ID, nil
	}
	tag, err := tx.Exec(ctx, `update beer_catalog set
		brewery=$2, name=$3, style=$4, category=$5, abv=$6, ibu=$7, ut_rating=$8, ut_count=$9,
		tags=$10, poster_url=$11, capacity_ml=$12, cost_cents=$13,
		price_150=$14, price_330=$15, price_500=$16, updated_at=now()
		where id=$1`,
		c.ID, c.Brewery, c.Name, c.Style, c.Category, c.ABV, c.IBU, c.UT, c.UTCount,
		c.Tags, c.PosterURL, c.CapacityML, c.CostCents, c.Price150, c.Price330, c.Price500)
	if err != nil {
		return 0, mapCatalogSaveErr(err)
	}
	if tag.RowsAffected() == 0 {
		return 0, platform.UserErr("历史酒款不存在")
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return c.ID, nil
}

// UpsertCatalogFromBeer 在进货入库或保存酒款时把最新资料沉淀到历史酒单。
func UpsertCatalogFromBeer(ctx context.Context, q platform.Querier, b Beer, capacityML, costCents int, updateKegSpec bool) error {
	return UpsertCatalogFromBeerWithCategories(ctx, q, b, capacityML, costCents, updateKegSpec, platform.DefaultBeerCategories)
}

// UpsertCatalogFromBeerWithCategories 在沉淀历史酒单时使用门店当前分类表推断缺失分类。
func UpsertCatalogFromBeerWithCategories(ctx context.Context, q platform.Querier, b Beer, capacityML, costCents int, updateKegSpec bool, allowed []string) error {
	return UpsertCatalogFromBeerFull(ctx, q, b, capacityML, costCents, updateKegSpec, false, allowed)
}

// UpsertCatalogFromBeerFull 支持选择是否在编辑清空白酒标时同步清空 beer_catalog.poster_url。
func UpsertCatalogFromBeerFull(ctx context.Context, q platform.Querier, b Beer, capacityML, costCents int, updateKegSpec, syncEmptyPoster bool, allowed []string) error {
	brewery := strings.TrimSpace(b.Brewery)
	name := strings.TrimSpace(b.Name)
	if name == "" {
		return nil
	}
	style := strings.TrimSpace(b.Style)
	cat := strings.TrimSpace(b.Category)
	if cat == "" {
		cat = platform.InferCategory(style, allowed)
	} else if matched, err := platform.ParseCategoryWithAllowed(cat, allowed); err == nil && matched != "" {
		cat = matched
	} else {
		cat = platform.CategoryLabel(cat)
	}
	poster := strings.TrimSpace(b.PosterURL)
	if !platform.ValidPosterURL(poster) {
		poster = ""
	}
	tags := b.Tags
	if tags == nil {
		tags = []string{}
	}
	capVal := capacityML
	if capVal <= 0 {
		capVal = DefaultCapacityML
	}
	costVal := max(costCents, 0)

	_, err := q.Exec(ctx, `insert into beer_catalog
		(brewery, name, style, category, abv, ibu, ut_rating, ut_count,
		 tags, poster_url, capacity_ml, cost_cents, price_150, price_330, price_500)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		on conflict (lower(btrim(brewery)), lower(btrim(name))) do update set
			brewery     = excluded.brewery,
			name        = excluded.name,
			style       = case when excluded.style <> '' then excluded.style else beer_catalog.style end,
			category    = case when excluded.category <> '' then excluded.category else beer_catalog.category end,
			abv         = coalesce(excluded.abv, beer_catalog.abv),
			ibu         = coalesce(excluded.ibu, beer_catalog.ibu),
			ut_rating   = coalesce(excluded.ut_rating, beer_catalog.ut_rating),
			ut_count    = coalesce(excluded.ut_count, beer_catalog.ut_count),
			tags        = case when cardinality(excluded.tags) > 0 then excluded.tags else beer_catalog.tags end,
			poster_url  = case when $17 or excluded.poster_url <> '' then excluded.poster_url else beer_catalog.poster_url end,
			capacity_ml = case when $16 and excluded.capacity_ml > 0 then excluded.capacity_ml else beer_catalog.capacity_ml end,
			cost_cents  = case when $16 then excluded.cost_cents else beer_catalog.cost_cents end,
			price_150   = case when excluded.price_150 > 0 or excluded.price_330 > 0 or excluded.price_500 > 0 then excluded.price_150 else beer_catalog.price_150 end,
			price_330   = case when excluded.price_150 > 0 or excluded.price_330 > 0 or excluded.price_500 > 0 then excluded.price_330 else beer_catalog.price_330 end,
			price_500   = case when excluded.price_150 > 0 or excluded.price_330 > 0 or excluded.price_500 > 0 then excluded.price_500 else beer_catalog.price_500 end,
			updated_at  = now()`,
		brewery, name, style, cat, b.ABV, b.IBU, b.UT, b.UTCount,
		tags, poster, capVal, costVal, max(b.Price150, 0), max(b.Price330, 0), max(b.Price500, 0),
		updateKegSpec, syncEmptyPoster,
	)
	return err
}

// ---------- 导入落库（防 23505 竞态） ----------

type PosterPayload struct {
	Filename string
	Data     []byte
}

type ImportFieldMask struct {
	Brewery    bool
	Style      bool
	Category   bool
	ABV        bool
	IBU        bool
	UT         bool
	UTCount    bool
	Tags       bool
	PosterURL  bool
	CapacityML bool
	CostCents  bool
	Price150   bool
	Price330   bool
	Price500   bool
}

type ImportItem struct {
	Beer       CatalogBeer
	Mask       ImportFieldMask
	Poster     *PosterPayload
	PosterFile string
}

type ImportResult struct {
	Inserted int
	Updated  int
	Skipped  int
}

func ApplyCatalogMergeWithCategories(dst CatalogBeer, src ImportItem, allowed []string) CatalogBeer {
	if src.Mask.Brewery {
		dst.Brewery = src.Beer.Brewery
	}
	dst.Name = src.Beer.Name
	if src.Mask.Style {
		dst.Style = src.Beer.Style
	}
	if src.Mask.Category {
		dst.Category = src.Beer.Category
	}
	if dst.Category == "" {
		dst.Category = platform.InferCategory(dst.Style, allowed)
	}
	if src.Mask.ABV {
		dst.ABV = src.Beer.ABV
	}
	if src.Mask.IBU {
		dst.IBU = src.Beer.IBU
	}
	if src.Mask.UT {
		dst.UT = src.Beer.UT
	}
	if src.Mask.UTCount {
		dst.UTCount = src.Beer.UTCount
	}
	if src.Mask.Tags {
		dst.Tags = src.Beer.Tags
	}
	if dst.Tags == nil {
		dst.Tags = []string{}
	}
	if src.Mask.PosterURL {
		dst.PosterURL = src.Beer.PosterURL
	}
	if src.Mask.CapacityML && src.Beer.CapacityML > 0 {
		dst.CapacityML = src.Beer.CapacityML
	}
	if dst.CapacityML <= 0 {
		dst.CapacityML = DefaultCapacityML
	}
	if src.Mask.CostCents {
		dst.CostCents = src.Beer.CostCents
	}
	if src.Mask.Price150 {
		dst.Price150 = src.Beer.Price150
	}
	if src.Mask.Price330 {
		dst.Price330 = src.Beer.Price330
	}
	if src.Mask.Price500 {
		dst.Price500 = src.Beer.Price500
	}
	return dst
}

func findCatalogForUpdateTx(ctx context.Context, tx pgx.Tx, brewery, name string) (CatalogBeer, error) {
	return scanCatalogBeer(tx.QueryRow(ctx, `select `+catalogCols+` from beer_catalog
		where lower(btrim(brewery)) = lower(btrim($1))
		  and lower(btrim(name))    = lower(btrim($2))
		for update`, brewery, name))
}

func insertCatalogDoNothingTx(ctx context.Context, tx pgx.Tx, c CatalogBeer) (pgconn.CommandTag, error) {
	return tx.Exec(ctx, `insert into beer_catalog
		(brewery, name, style, category, abv, ibu, ut_rating, ut_count,
		 tags, poster_url, capacity_ml, cost_cents, price_150, price_330, price_500)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		on conflict (lower(btrim(brewery)), lower(btrim(name))) do nothing`,
		c.Brewery, c.Name, c.Style, c.Category, c.ABV, c.IBU, c.UT, c.UTCount,
		c.Tags, c.PosterURL, c.CapacityML, c.CostCents, c.Price150, c.Price330, c.Price500)
}

func ImportCatalogBeers(ctx context.Context, pool *pgxpool.Pool, items []ImportItem, mode string) (ImportResult, error) {
	return ImportCatalogBeersWithCategories(ctx, pool, items, mode, platform.DefaultBeerCategories)
}

func ImportCatalogBeersWithCategories(ctx context.Context, pool *pgxpool.Pool, items []ImportItem, mode string, allowed []string) (ImportResult, error) {
	return ImportCatalogBeersWithPosters(ctx, pool, nil, items, mode, allowed)
}

func resolveImportCategory(rawCat, style string, allowed []string, existingCat string) string {
	cat := strings.TrimSpace(rawCat)
	if cat != "" {
		if matched, err := platform.ParseCategoryWithAllowed(cat, allowed, existingCat); err == nil && matched != "" {
			return matched
		}
		if existingCat != "" {
			return existingCat
		}
		return platform.InferCategory(style, allowed)
	}
	if existingCat != "" {
		return existingCat
	}
	return platform.InferCategory(style, allowed)
}

// ImportCatalogBeersWithPosters 在单事务导入历史酒单的同时落盘压缩包内酒标并在失败/跳过/替换时自动回收孤儿图片。
// 远程酒标不在 HTTP 请求内同步阻塞下载，而是在事务提交后异步本地化。
func ImportCatalogBeersWithPosters(ctx context.Context, pool *pgxpool.Pool, store *PosterStore, items []ImportItem, mode string, allowed []string) (ImportResult, error) {
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "skip" {
		return ImportResult{}, platform.UserErr("不支持的导入模式")
	}
	if len(allowed) == 0 {
		allowed = platform.DefaultBeerCategories
	}

	work := slices.Clone(items)
	type pendingPoster struct {
		name string
		data []byte
	}
	pendingPosters := make(map[string]pendingPoster)

	// 1) 开启任何数据库事务与磁盘写入前，先完成全部行的字段/图片合法性预检，失败直接返回且零 DB 锁、零磁盘污染。
	for i := range work {
		it := &work[i]
		if strings.TrimSpace(it.Beer.Name) == "" {
			return ImportResult{}, platform.UserErr("酒款名称不能为空")
		}
		if store != nil {
			switch {
			case it.Poster != nil && len(it.Poster.Data) > 0:
				name, savedURL, err := store.prepareDedupPoster(it.Poster.Data)
				if err != nil {
					return ImportResult{}, err
				}
				if _, dup := pendingPosters[savedURL]; !dup {
					pendingPosters[savedURL] = pendingPoster{name: name, data: it.Poster.Data}
				}
				it.Beer.PosterURL = savedURL
				it.Mask.PosterURL = true
			case IsLocalPosterURL(it.Beer.PosterURL) && !store.Exists(it.Beer.PosterURL):
				it.Beer.PosterURL = ""
			}
		}

		// 预检静态字段约束（名称、文字长度、酒标 URL、数值范围、成本/售价非负等）；分类保留 P2-17 历史备份兼容。
		checkItem := *it
		if checkItem.Mask.Category {
			checkItem.Beer.Category = resolveImportCategory(checkItem.Beer.Category, checkItem.Beer.Style, allowed, "")
		}
		candidate := ApplyCatalogMergeWithCategories(CatalogBeer{CapacityML: DefaultCapacityML, Tags: []string{}}, checkItem, allowed)
		var extraCat []string
		if candidate.Category != "" {
			extraCat = []string{candidate.Category}
		}
		if _, err := PrepareCatalogBeerWithCategories(candidate, allowed, extraCat...); err != nil {
			return ImportResult{}, err
		}
	}

	var createdFiles []string
	createdSet := make(map[string]bool)
	committed := false
	defer func() {
		if !committed && store != nil && len(createdFiles) > 0 {
			CleanupUnusedPosters(context.WithoutCancel(ctx), pool, store, createdFiles...)
		}
	}()

	// 2) 按 URL 升序先在事务外将合法新酒标落盘（fsync 不占用 Postgres 连接与咨询锁）。
	lockSet := make(map[string]struct{})
	for _, it := range work {
		if IsLocalPosterURL(it.Beer.PosterURL) {
			lockSet[strings.TrimSpace(it.Beer.PosterURL)] = struct{}{}
		}
	}
	lockURLs := make([]string, 0, len(lockSet))
	for u := range lockSet {
		lockURLs = append(lockURLs, u)
	}
	slices.Sort(lockURLs)
	if store != nil {
		for _, u := range lockURLs {
			if p, ok := pendingPosters[u]; ok {
				created, err := store.persistPoster(p.name, p.data, true)
				if err != nil {
					return ImportResult{}, err
				}
				if created {
					createdFiles = append(createdFiles, u)
					createdSet[u] = true
				}
			}
		}
	}

	// 3) 开启短事务：按升序拿酒标咨询锁并快速复核文件在场（防极端并发清理），随后落库 beer_catalog。
	tx, err := pool.Begin(ctx)
	if err != nil {
		return ImportResult{}, err
	}
	defer tx.Rollback(ctx)

	for _, u := range lockURLs {
		if err := LockPosterURLTx(ctx, tx, u); err != nil {
			return ImportResult{}, err
		}
	}
	if store != nil {
		for _, u := range lockURLs {
			if p, ok := pendingPosters[u]; ok && !store.Exists(u) {
				created, err := store.persistPoster(p.name, p.data, true)
				if err != nil {
					return ImportResult{}, err
				}
				if created && !createdSet[u] {
					createdFiles = append(createdFiles, u)
					createdSet[u] = true
				}
			}
		}
	}

	var res ImportResult
	var cleanupCandidates []string
	var remotePosterURLs []string
	for _, it := range work {
		if mode == "skip" {
			resolvedIt := it
			if resolvedIt.Mask.Category {
				resolvedIt.Beer.Category = resolveImportCategory(resolvedIt.Beer.Category, resolvedIt.Beer.Style, allowed, "")
			}
			c, err := PrepareCatalogBeerWithCategories(ApplyCatalogMergeWithCategories(CatalogBeer{CapacityML: DefaultCapacityML, Tags: []string{}}, resolvedIt, allowed), allowed)
			if err != nil {
				return ImportResult{}, err
			}
			tag, err := insertCatalogDoNothingTx(ctx, tx, c)
			if err != nil {
				return ImportResult{}, err
			}
			if tag.RowsAffected() == 0 {
				if createdSet[c.PosterURL] {
					cleanupCandidates = append(cleanupCandidates, c.PosterURL)
				}
				res.Skipped++
			} else {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.PosterURL)), "http") {
					remotePosterURLs = append(remotePosterURLs, c.PosterURL)
				}
				res.Inserted++
			}
			continue
		}

		existing, err := findCatalogForUpdateTx(ctx, tx, it.Beer.Brewery, it.Beer.Name)
		if errors.Is(err, pgx.ErrNoRows) {
			resolvedIt := it
			if resolvedIt.Mask.Category {
				resolvedIt.Beer.Category = resolveImportCategory(resolvedIt.Beer.Category, resolvedIt.Beer.Style, allowed, "")
			}
			c, perr := PrepareCatalogBeerWithCategories(ApplyCatalogMergeWithCategories(CatalogBeer{CapacityML: DefaultCapacityML, Tags: []string{}}, resolvedIt, allowed), allowed)
			if perr != nil {
				return ImportResult{}, perr
			}
			tag, ierr := insertCatalogDoNothingTx(ctx, tx, c)
			if ierr != nil {
				return ImportResult{}, ierr
			}
			if tag.RowsAffected() > 0 {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.PosterURL)), "http") {
					remotePosterURLs = append(remotePosterURLs, c.PosterURL)
				}
				res.Inserted++
				continue
			}
			existing, err = findCatalogForUpdateTx(ctx, tx, it.Beer.Brewery, it.Beer.Name)
		}
		if err != nil {
			return ImportResult{}, err
		}
		resolvedIt := it
		if resolvedIt.Mask.Category {
			nextStyle := existing.Style
			if resolvedIt.Mask.Style {
				nextStyle = resolvedIt.Beer.Style
			}
			resolvedIt.Beer.Category = resolveImportCategory(resolvedIt.Beer.Category, nextStyle, allowed, existing.Category)
		}
		merged, err := PrepareCatalogBeerWithCategories(ApplyCatalogMergeWithCategories(existing, resolvedIt, allowed), allowed, existing.Category)
		if err != nil {
			return ImportResult{}, err
		}
		if _, err := tx.Exec(ctx, `update beer_catalog set
			brewery=$2, name=$3, style=$4, category=$5, abv=$6, ibu=$7, ut_rating=$8, ut_count=$9,
			tags=$10, poster_url=$11, capacity_ml=$12, cost_cents=$13,
			price_150=$14, price_330=$15, price_500=$16, updated_at=now()
			where id=$1`,
			existing.ID, merged.Brewery, merged.Name, merged.Style, merged.Category,
			merged.ABV, merged.IBU, merged.UT, merged.UTCount, merged.Tags, merged.PosterURL,
			merged.CapacityML, merged.CostCents, merged.Price150, merged.Price330, merged.Price500,
		); err != nil {
			return ImportResult{}, err
		}
		if existing.PosterURL != merged.PosterURL && IsLocalPosterURL(existing.PosterURL) {
			cleanupCandidates = append(cleanupCandidates, existing.PosterURL)
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(merged.PosterURL)), "http") {
			remotePosterURLs = append(remotePosterURLs, merged.PosterURL)
		}
		res.Updated++
	}

	if err := tx.Commit(ctx); err != nil {
		return ImportResult{}, err
	}
	committed = true
	CleanupUnusedPosters(ctx, pool, store, cleanupCandidates...)
	TriggerAsyncLocalize(pool, store, remotePosterURLs)
	return res, nil
}
