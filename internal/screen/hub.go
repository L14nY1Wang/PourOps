package screen

import (
	"sync"

	"pourops/internal/event"
)

const (
	maxScreenSSEClients = 64
	defaultMaxSSEPerIP  = 6
)

type sseClient struct {
	ip  string
	seq uint64
}

// Hub 维护在线电视页面 SSE 连接，并订阅领域事件 EventScreenChanged 自动通知刷新酒单。
type Hub struct {
	mu      sync.Mutex
	clients map[chan struct{}]sseClient
	done    chan struct{}
	closed  bool
	version uint64
	nextSeq uint64
}

func NewHub(bus *event.EventBus) *Hub {
	h := &Hub{
		clients: make(map[chan struct{}]sseClient),
		done:    make(chan struct{}),
	}
	if bus != nil {
		bus.Subscribe(func(event.Event) {
			h.Broadcast()
		}, event.EventScreenChanged)
	}
	return h
}

// Version 返回单调递增的酒单变更事件版本号，供 SSE id 与 Last-Event-ID 断线补推使用。
func (h *Hub) Version() uint64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.version
}

// SubscribeChecked 注册一个 SSE 订阅通道；当连接达上限或 Hub 已关闭时返回 ok=false。
func (h *Hub) SubscribeChecked() (chan struct{}, <-chan struct{}, bool) {
	return h.SubscribeForIP("", 0)
}

// SubscribeForIP 按来源 IP 注册 SSE 订阅通道；同 IP 超过 maxPerIP 时自动淘汰该 IP 最旧连接以回收僵尸槽位，
// 全局达到 maxScreenSSEClients 或 Hub 已关闭时返回 ok=false。被淘汰连接的通道会被关闭。
func (h *Hub) SubscribeForIP(ip string, maxPerIP int) (chan struct{}, <-chan struct{}, bool) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients == nil {
		h.clients = make(map[chan struct{}]sseClient)
	}
	if h.done == nil {
		h.done = make(chan struct{})
	}
	if h.closed {
		return nil, h.done, false
	}
	if ip != "" && maxPerIP > 0 {
		for {
			sameIP := 0
			var oldestCh chan struct{}
			var oldestSeq uint64
			for cch, meta := range h.clients {
				if meta.ip != ip {
					continue
				}
				sameIP++
				if oldestCh == nil || meta.seq < oldestSeq {
					oldestCh = cch
					oldestSeq = meta.seq
				}
			}
			if sameIP < maxPerIP || oldestCh == nil {
				break
			}
			delete(h.clients, oldestCh)
			close(oldestCh)
		}
	}
	if len(h.clients) >= maxScreenSSEClients {
		return nil, h.done, false
	}
	h.nextSeq++
	h.clients[ch] = sseClient{ip: ip, seq: h.nextSeq}
	return ch, h.done, true
}

func (h *Hub) Unsubscribe(ch chan struct{}) {
	if h == nil || ch == nil {
		return
	}
	h.mu.Lock()
	delete(h.clients, ch)
	h.mu.Unlock()
}

// Close 主动唤醒并断开全部 SSE 连接，使 HTTP Server 优雅关停不再等待长连接过期。
func (h *Hub) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	if h.done != nil {
		close(h.done)
	}
}

func (h *Hub) Broadcast() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.version++
	for ch := range h.clients {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
