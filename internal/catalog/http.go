package catalog

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/ui"
)

// CatalogPage 是历史酒单管理页（/admin/catalog）的模板 ViewModel。
type CatalogPage struct {
	ui.Layout
	Q           string
	Category    string
	Items       []CatalogBeer
	TotalCount  int
	PosterStats PosterDirStats
}

// Service 提供本地酒标静态访问、历史酒单管理以及系统设置内的历史酒单导入导出接口。
type Service struct {
	pool     *pgxpool.Pool
	settings *settings.SettingsStore
	codecs   *CodecRegistry
	posters  *PosterStore
	renderer *ui.Renderer
}

func NewService(pool *pgxpool.Pool, settings *settings.SettingsStore, codecs *CodecRegistry, posters *PosterStore) *Service {
	if codecs == nil {
		var catsFn func() []string
		if settings != nil {
			catsFn = settings.BeerCategories
		}
		codecs = NewDefaultCodecRegistryWithOptions(catsFn, posters)
	}
	return &Service{
		pool:     pool,
		settings: settings,
		codecs:   codecs,
		posters:  posters,
	}
}

// SetRenderer 注入 HTML 渲染器以启用 /admin/catalog 历史酒单管理页面。
func (s *Service) SetRenderer(r *ui.Renderer) {
	s.renderer = r
}

func (s *Service) RegisterRoutes(mux *http.ServeMux, guards ui.Guards) {
	mux.HandleFunc("GET /posters/{name}", s.ServePoster)
	mux.HandleFunc("GET /admin/settings/catalog/export", guards.Boss(s.CatalogExport))
	mux.HandleFunc("POST /admin/settings/catalog/import", guards.Boss(s.CatalogImport))
	mux.HandleFunc("GET /admin/catalog", guards.Auth(s.CatalogList))
	mux.HandleFunc("POST /admin/catalog/{id}/delete", guards.Auth(s.CatalogDelete))
	mux.HandleFunc("POST /admin/catalog/cleanup-posters", guards.Auth(s.CatalogCleanupPosters))
}

func (s *Service) ServePoster(w http.ResponseWriter, r *http.Request) {
	if s.posters == nil {
		http.NotFound(w, r)
		return
	}
	s.posters.ServePoster(w, r)
}

func (s *Service) currentBrand() string {
	if s.settings != nil {
		return s.settings.Brand()
	}
	return "PourOps"
}

func (s *Service) currentCategories() []string {
	if s.settings != nil {
		return s.settings.BeerCategories()
	}
	return platform.DefaultBeerCategories
}

func (s *Service) CatalogExport(w http.ResponseWriter, r *http.Request) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "zip"
	}
	switch format {
	case "zip", "json", "csv":
	default:
		http.Error(w, "不支持的导出格式（仅支持 zip、json 或 csv）", http.StatusBadRequest)
		return
	}
	codec, ok := s.codecs.Find(format)
	if !ok {
		http.Error(w, "历史酒单编码器未启用", http.StatusInternalServerError)
		return
	}

	items, err := ListCatalogBeers(r.Context(), s.pool, "", "")
	if err != nil {
		log.Printf("catalog export (%s): %v", format, err)
		http.Error(w, "导出历史酒单失败", http.StatusInternalServerError)
		return
	}

	now := time.Now()
	stamp := now.In(platform.ReportZone).Format("20060102")
	if zc, isZIP := codec.(ZIPCodec); isZIP {
		prepared, err := zc.PrepareExport(items, s.currentBrand(), now)
		if err != nil {
			if msg, ok := platform.UserErrorMessage(err); ok {
				http.Error(w, msg, http.StatusBadRequest)
				return
			}
			log.Printf("catalog export zip prepare: %v", err)
			http.Error(w, "生成历史酒单压缩包失败", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", codec.ContentType())
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="beer-catalog-%s%s"`, stamp, codec.FileExt()))
		if err := prepared.WriteArchive(w); err != nil {
			log.Printf("catalog export zip stream: %v", err)
		}
		return
	}

	data, err := codec.Encode(items, s.currentBrand(), now)
	if err != nil {
		if msg, ok := platform.UserErrorMessage(err); ok {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		log.Printf("catalog export (%s): %v", format, err)
		http.Error(w, "生成历史酒单导出文件失败", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", codec.ContentType())
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="beer-catalog-%s%s"`, stamp, codec.FileExt()))
	_, _ = w.Write(data)
}

func (s *Service) CatalogList(w http.ResponseWriter, r *http.Request) {
	if s.renderer == nil {
		http.Error(w, "模板渲染器未初始化", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	cat := strings.TrimSpace(r.URL.Query().Get("category"))
	items, err := ListCatalogBeers(ctx, s.pool, q, cat)
	if err != nil {
		log.Printf("catalog list: %v", err)
		http.Error(w, "加载历史酒单失败，请稍后重试", http.StatusInternalServerError)
		return
	}
	total, err := CountCatalogBeers(ctx, s.pool)
	if err != nil {
		log.Printf("catalog count: %v", err)
		http.Error(w, "加载历史酒单统计失败，请稍后重试", http.StatusInternalServerError)
		return
	}
	var posterStats PosterDirStats
	if s.posters != nil {
		posterStats = s.posters.Stats()
	}
	w.Header().Set("Cache-Control", "no-store")
	s.renderer.Render(w, r, "admin/catalog.html", &CatalogPage{
		Layout:      ui.Layout{Title: "历史酒单", Nav: "catalog"},
		Q:           q,
		Category:    cat,
		Items:       items,
		TotalCount:  total,
		PosterStats: posterStats,
	})
}

func (s *Service) CatalogDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id <= 0 {
		platform.RedirectErr(w, r, "/admin/catalog", "历史酒款不存在")
		return
	}
	oldPoster, err := DeleteCatalogBeer(r.Context(), s.pool, id)
	if err != nil {
		if msg, ok := platform.UserErrorMessage(err); ok {
			platform.RedirectErr(w, r, "/admin/catalog", msg)
			return
		}
		log.Printf("catalog delete (%d): %v", id, err)
		platform.RedirectErr(w, r, "/admin/catalog", "删除历史酒款失败，请稍后重试")
		return
	}
	CleanupUnusedPosters(r.Context(), s.pool, s.posters, oldPoster)
	platform.RedirectMsg(w, r, "/admin/catalog", "已删除历史酒款记录")
}

func (s *Service) CatalogCleanupPosters(w http.ResponseWriter, r *http.Request) {
	if s.posters == nil {
		platform.RedirectErr(w, r, "/admin/catalog", "酒标存储未初始化")
		return
	}
	removed, err := CleanupOrphanPosters(r.Context(), s.pool, s.posters, 5*time.Minute)
	if err != nil {
		log.Printf("catalog cleanup posters: %v", err)
		platform.RedirectErr(w, r, "/admin/catalog", "清理孤儿酒标失败，请稍后重试")
		return
	}
	if removed == 0 {
		platform.RedirectMsg(w, r, "/admin/catalog", "未发现需要清理的孤儿酒标文件")
		return
	}
	platform.RedirectMsg(w, r, "/admin/catalog", fmt.Sprintf("已清理 %d 个无引用的孤儿酒标文件", removed))
}

func (s *Service) CatalogImport(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, ImportArchiveMaxBytes+64*1024)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		platform.RedirectErr(w, r, "/admin/settings", "上传压缩包过大或格式错误（上限 50MB）")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		platform.RedirectErr(w, r, "/admin/settings", "请先选择要导入的 .zip 历史酒单压缩包")
		return
	}
	defer file.Close()

	zipCodec, ok := s.codecs.Find("zip")
	if !ok {
		platform.RedirectErr(w, r, "/admin/settings", "压缩包解码器未启用")
		return
	}

	lowerName := strings.ToLower(strings.TrimSpace(hdr.Filename))
	var items []ImportItem
	decoded := false
	if ra, hasRA := file.(io.ReaderAt); hasRA {
		if dec, hasDecRA := zipCodec.(interface {
			DecodeReaderAt(io.ReaderAt, int64) ([]ImportItem, error)
		}); hasDecRA {
			size := hdr.Size
			if rs, ok := file.(io.Seeker); ok {
				if end, serr := rs.Seek(0, io.SeekEnd); serr == nil {
					size = end
					_, _ = rs.Seek(0, io.SeekStart)
				}
			}
			if size > ImportArchiveMaxBytes {
				platform.RedirectErr(w, r, "/admin/settings", "导入压缩包不能超过 50MB")
				return
			}
			var head [4]byte
			n, _ := ra.ReadAt(head[:], 0)
			if !strings.HasSuffix(lowerName, ".zip") && !hasZIPMagic(head[:n]) {
				platform.RedirectErr(w, r, "/admin/settings", "请上传本系统导出的 .zip 历史酒单压缩包")
				return
			}
			items, err = dec.DecodeReaderAt(ra, size)
			decoded = true
		}
	}
	if !decoded {
		raw, rerr := io.ReadAll(io.LimitReader(file, ImportArchiveMaxBytes+1))
		if rerr != nil {
			platform.RedirectErr(w, r, "/admin/settings", "读取上传压缩包失败")
			return
		}
		if len(raw) > ImportArchiveMaxBytes {
			platform.RedirectErr(w, r, "/admin/settings", "导入压缩包不能超过 50MB")
			return
		}
		if !strings.HasSuffix(lowerName, ".zip") && !hasZIPMagic(raw) {
			platform.RedirectErr(w, r, "/admin/settings", "请上传本系统导出的 .zip 历史酒单压缩包")
			return
		}
		items, err = zipCodec.Decode(raw)
	}
	if err != nil {
		platform.RedirectErr(w, r, "/admin/settings", err.Error())
		return
	}

	mode := strings.TrimSpace(r.FormValue("mode"))
	res, err := ImportCatalogBeersWithPosters(r.Context(), s.pool, s.posters, items, mode, s.currentCategories())
	if err != nil {
		if msg, ok := platform.UserErrorMessage(err); ok {
			platform.RedirectErr(w, r, "/admin/settings", "导入失败："+msg)
			return
		}
		log.Printf("catalog import: %v", err)
		platform.RedirectErr(w, r, "/admin/settings", "导入失败，请稍后重试")
		return
	}
	msg := fmt.Sprintf("导入完成：新增 %d 款，更新 %d 款，跳过 %d 款", res.Inserted, res.Updated, res.Skipped)
	platform.RedirectMsg(w, r, "/admin/settings", msg)
}
