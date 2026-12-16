package connage

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// get sends a request with client and reports whether it reused a pooled connection and whether the server asked
// to close it.
func get(t *testing.T, client *http.Client, url string) (reused, closed bool) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	}))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return reused, resp.Close
}

func newServer(maxAge time.Duration, conns *atomic.Int64) *httptest.Server {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	ts := httptest.NewUnstartedServer(Limit(maxAge, ok))
	ts.Config.ConnContext = ConnContext
	ts.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	ts.Start()
	return ts
}

// A young connection is reused; once it is older than the limit the server asks the client to close it, and the
// next request arrives on a new connection.
func TestOldConnectionIsClosedAndClientReconnects(t *testing.T) {
	var conns atomic.Int64
	ts := newServer(100*time.Millisecond, &conns)
	defer ts.Close()
	client := &http.Client{Transport: &http.Transport{}}

	if _, closed := get(t, client, ts.URL); closed {
		t.Fatal("first response on a new connection asked to close")
	}
	if reused, closed := get(t, client, ts.URL); !reused || closed {
		t.Fatalf("second request: reused=%v closed=%v, want true false", reused, closed)
	}
	time.Sleep(150 * time.Millisecond)
	if reused, closed := get(t, client, ts.URL); !reused || !closed {
		t.Fatalf("request on the old connection: reused=%v closed=%v, want true true", reused, closed)
	}
	if reused, _ := get(t, client, ts.URL); reused {
		t.Fatal("request after Connection: close reused the old connection")
	}
	if n := conns.Load(); n != 2 {
		t.Fatalf("server saw %d connections, want 2", n)
	}
}

// With the limit switched off, a connection is reused indefinitely.
func TestZeroMaxAgeKeepsConnections(t *testing.T) {
	var conns atomic.Int64
	ts := newServer(0, &conns)
	defer ts.Close()
	client := &http.Client{Transport: &http.Transport{}}
	for i := 0; i < 3; i++ {
		get(t, client, ts.URL)
		time.Sleep(20 * time.Millisecond)
	}
	if n := conns.Load(); n != 1 {
		t.Fatalf("server saw %d connections, want 1", n)
	}
}

// Many clients at once (run with -race): every request succeeds and old connections get replaced.
func TestConcurrentClients(t *testing.T) {
	var conns atomic.Int64
	ts := newServer(20*time.Millisecond, &conns)
	defer ts.Close()
	var wg sync.WaitGroup
	for c := 0; c < 10; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Transport: &http.Transport{}}
			for i := 0; i < 20; i++ {
				resp, err := client.Get(ts.URL)
				if err != nil {
					t.Error(err)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	if n := conns.Load(); n <= 10 {
		t.Fatalf("server saw %d connections; old connections were never replaced", n)
	}
}
