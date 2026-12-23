package screen

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/catalog"
	"pourops/internal/platform"
	"pourops/internal/settings"
	"pourops/internal/ui"
)

type ScreenPage struct {
	ui.Layout
}

type PlaylistCup struct {
	ML    int    `json:"ml"`
	Size  string `json:"size"`
	Price string `json:"price"`
}

type PlaylistItem struct {
	No        string        `json:"no"`
	Brewery   string        `json:"brewery"`
	Name      string        `json:"name"`
	Style     string        `json:"style"`
	Category  string        `json:"category"`
	Tags      []string      `json:"tags"`
	SalesTags []string      `json:"sales_tags"`
	ABV       *float64      `json:"abv,omitempty"`
	IBU       *int          `json:"ibu,omitempty"`
	Size      string        `json:"size"`
	Price     string        `json:"price"`
	Cups      []PlaylistCup `json:"cups,omitempty"`
	UT        *float64      `json:"ut_rating,omitempty"`
	UTCount   *int          `json:"ut_count,omitempty"`
	Poster    string        `json:"poster"`
	Sold      bool          `json:"sold"`
}

// Service 提供电视酒单静态屏与实时 SSE 接口。
type Service struct {
	pool     *pgxpool.Pool
	hub      *Hub
	settings *settings.SettingsStore
	renderer *ui.Renderer
	staticFS fs.FS
}

func NewService(pool *pgxpool.Pool, hub *Hub, cfg *settings.SettingsStore, renderer *ui.Renderer, staticFS fs.FS) *Service {
	return &Service{
		pool:     pool,
		hub:      hub,
		settings: cfg,
		renderer: renderer,
		staticFS: staticFS,
	}
}

func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/screen/playlist", s.Playlist)
	mux.HandleFunc("GET /api/screen/events", s.Events)
	mux.HandleFunc("GET /screen/", s.Page)
	mux.HandleFunc("GET /screen", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/screen/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /screen/playlist.json", s.PlaylistJSON)
}

func (s *Service) brand() string {
	if s.settings != nil {
		return s.settings.Brand()
	}
	return "PourOps"
}

func (s *Service) Page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/screen/" {
		http.NotFound(w, r)
		return
	}
	if s.renderer == nil {
		http.Error(w, "模板渲染器未初始化", http.StatusInternalServerError)
		return
	}
	s.renderer.RenderShell(w, r, "screen/screen.html", "screen", &ScreenPage{})
}

func (s *Service) PlaylistJSON(w http.ResponseWriter, r *http.Request) {
	if s.staticFS == nil {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(s.staticFS, "static/screen/playlist.json")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

const sseWriteTimeout = 3 * time.Second

func normalizeScreenIP(addr netip.Addr) string {
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

func screenClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if platform.TrustProxy() {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if cand := strings.TrimSpace(parts[i]); cand != "" {
					if addr, err := netip.ParseAddr(cand); err == nil {
						return normalizeScreenIP(addr)
					}
				}
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if addr, err := netip.ParseAddr(xri); err == nil {
				return normalizeScreenIP(addr)
			}
		}
	}
	raw := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		return normalizeScreenIP(addr)
	}
	return raw
}

func (s *Service) Playlist(w http.ResponseWriter, r *http.Request) {
	beers, err := catalog.ListScreenBeers(r.Context(), s.pool)
	if err != nil {
		log.Printf("screen playlist: %v", err)
		http.Error(w, "暂时无法读取酒单", http.StatusInternalServerError)
		return
	}
	items := make([]PlaylistItem, 0, len(beers))
	var cats []string
	if s.settings != nil {
		cats = s.settings.BeerCategories()
	}
	for _, b := range beers {
		if strings.TrimSpace(b.No) == "" {
			continue
		}
		cat := platform.CategoryLabel(b.Category)
		if cat == "" {
			cat = platform.InferCategory(b.Style, cats)
		}
		beerCups := b.Cups()
		cups := make([]PlaylistCup, 0, len(beerCups))
		for _, c := range beerCups {
			cups = append(cups, PlaylistCup{
				ML:    c.ML,
				Size:  c.MLText(),
				Price: c.Price(),
			})
		}
		price := ""
		if b.PriceCents > 0 {
			price = platform.PriceText(b.PriceCents)
		}
		items = append(items, PlaylistItem{
			No: b.No, Brewery: b.Brewery, Name: b.Name, Style: b.Style, Category: cat,
			Tags: b.Tags, SalesTags: b.SalesTags, ABV: b.ABV, IBU: b.IBU, Size: b.Size,
			Price: price, Cups: cups, UT: b.UT, UTCount: b.UTCount, Poster: b.PosterURL,
			Sold: b.OnScreen,
		})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"brand":      s.brand(),
		"show_clock": true,
		"items":      items,
	})
}

func (s *Service) Events(w http.ResponseWriter, r *http.Request) {
	if _, ok := w.(http.Flusher); !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	if s.hub == nil {
		http.Error(w, "screen hub unavailable", http.StatusServiceUnavailable)
		return
	}
	ch, hubDone, ok := s.hub.SubscribeForIP(screenClientIP(r), defaultMaxSSEPerIP)
	if !ok {
		http.Error(w, "屏幕订阅连接数已达上限", http.StatusServiceUnavailable)
		return
	}
	defer s.hub.Unsubscribe(ch)

	curVer := s.hub.Version()
	var lastVer uint64
	hasLastVer := false
	if rawLast := strings.TrimSpace(r.Header.Get("Last-Event-ID")); rawLast != "" {
		if parsed, err := strconv.ParseUint(rawLast, 10, 64); err == nil {
			lastVer = parsed
			hasLastVer = true
		}
	}

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	w.WriteHeader(http.StatusOK)
	if hasLastVer && curVer != lastVer {
		if _, err := w.Write([]byte(fmt.Sprintf("id: %d\ndata: changed\n\n", curVer))); err != nil {
			return
		}
	}
	if err := rc.Flush(); err != nil {
		return
	}
	_ = rc.SetWriteDeadline(time.Time{})

	writeSSE := func(msg []byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		if _, err := w.Write(msg); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return true
	}

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-hubDone:
			return
		case _, open := <-ch:
			if !open {
				return
			}
			ver := s.hub.Version()
			if !writeSSE([]byte(fmt.Sprintf("id: %d\ndata: changed\n\n", ver))) {
				return
			}
		case <-ping.C:
			if !writeSSE([]byte(": ping\n\n")) {
				return
			}
		}
	}
}
