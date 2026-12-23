package screen

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestHubZeroValueLazyInitVersionAndPerIPEviction(t *testing.T) {
	// 零值 Hub 不应因未初始化 clients map 而 panic。
	var zeroHub Hub
	ch0, _, ok := zeroHub.SubscribeChecked()
	if !ok {
		t.Fatal("zero-value Hub SubscribeChecked should succeed")
	}
	defer zeroHub.Unsubscribe(ch0)
	if zeroHub.Version() != 0 {
		t.Fatalf("initial Version() = %d, want 0", zeroHub.Version())
	}
	zeroHub.Broadcast()
	zeroHub.Broadcast()
	if zeroHub.Version() != 2 {
		t.Fatalf("Version() after 2 broadcasts = %d, want 2", zeroHub.Version())
	}
	zeroHub.Close()

	// 同 IP 超过 maxPerIP 时自动淘汰该 IP 最旧连接并关闭其通道，不影响其他 IP。
	hub := NewHub(nil)
	defer hub.Close()
	otherCh, _, ok := hub.SubscribeForIP("198.51.100.2", defaultMaxSSEPerIP)
	if !ok {
		t.Fatal("other IP subscribe failed")
	}
	defer hub.Unsubscribe(otherCh)

	sameIP := make([]chan struct{}, 0, defaultMaxSSEPerIP+1)
	for i := range defaultMaxSSEPerIP {
		ch, _, ok := hub.SubscribeForIP("198.51.100.1", defaultMaxSSEPerIP)
		if !ok {
			t.Fatalf("same-IP subscribe %d failed", i)
		}
		sameIP = append(sameIP, ch)
	}
	// 第 7 个同 IP 连接应淘汰第 1 个连接。
	ch7, _, ok := hub.SubscribeForIP("198.51.100.1", defaultMaxSSEPerIP)
	if !ok {
		t.Fatal("7th same-IP subscribe should evict oldest and succeed")
	}
	sameIP = append(sameIP, ch7)
	defer func() {
		for _, ch := range sameIP[1:] {
			hub.Unsubscribe(ch)
		}
	}()

	select {
	case _, open := <-sameIP[0]:
		if open {
			t.Fatal("oldest same-IP channel should be closed on eviction")
		}
	default:
		t.Fatal("oldest same-IP channel was not closed on eviction")
	}
	select {
	case <-otherCh:
		t.Fatal("different IP channel must not be evicted")
	default:
	}
}

func TestScreenEventsHTTP2HeadersEventIDAndLastEventIDReplay(t *testing.T) {
	hub := NewHub(nil)
	defer hub.Close()
	hub.Broadcast() // version = 1
	hub.Broadcast() // version = 2

	svc := NewService(nil, hub, nil, nil, fstest.MapFS{})

	// 1) Last-Event-ID=1 落后于当前版本 2：连接建立后立即补推 id: 2 / data: changed，且不含 Connection: keep-alive。
	ctx1, cancel1 := context.WithCancel(context.Background())
	req1 := httptest.NewRequest(http.MethodGet, "/api/screen/events", nil).WithContext(ctx1)
	req1.RemoteAddr = "192.0.2.10:1234"
	req1.Header.Set("Last-Event-ID", "1")
	rec1 := flushRecorder{httptest.NewRecorder()}

	done1 := make(chan struct{})
	go func() {
		svc.Events(rec1, req1)
		close(done1)
	}()

	time.Sleep(30 * time.Millisecond)
	hub.Broadcast() // version = 3
	time.Sleep(30 * time.Millisecond)
	cancel1()

	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE handler did not exit on context cancel")
	}

	if rec1.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec1.Code)
	}
	if connHdr := rec1.Header().Get("Connection"); connHdr != "" {
		t.Fatalf("HTTP/2 forbidden Connection header present: %q", connHdr)
	}
	body1 := rec1.Body.String()
	if !strings.Contains(body1, "id: 2\ndata: changed\n\n") {
		t.Fatalf("missing Last-Event-ID catch-up push for version 2: %q", body1)
	}
	if !strings.Contains(body1, "id: 3\ndata: changed\n\n") {
		t.Fatalf("missing live broadcast push for version 3: %q", body1)
	}

	// 2) Last-Event-ID 已等于当前版本 3：不补推旧事件。
	ctx2, cancel2 := context.WithCancel(context.Background())
	req2 := httptest.NewRequest(http.MethodGet, "/api/screen/events", nil).WithContext(ctx2)
	req2.RemoteAddr = "192.0.2.11:1234"
	req2.Header.Set("Last-Event-ID", "3")
	rec2 := flushRecorder{httptest.NewRecorder()}

	done2 := make(chan struct{})
	go func() {
		svc.Events(rec2, req2)
		close(done2)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel2()
	<-done2
	if strings.Contains(rec2.Body.String(), "data: changed") {
		t.Fatalf("up-to-date Last-Event-ID should not trigger catch-up push: %q", rec2.Body.String())
	}
}
