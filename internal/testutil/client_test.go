package testutil

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestHTTPClient_ConcurrentRequestsCarryTheToken(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		auths = append(auths, r.Header.Get("Authorization"))
	}))
	defer srv.Close()

	client := HTTPClient("secret")
	const n = 16
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Errorf("request: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}()
	}
	wg.Wait()

	if len(auths) != n {
		t.Fatalf("recorded %d authorizations, want %d", len(auths), n)
	}
	for i, a := range auths {
		if a != "Bearer secret" {
			t.Errorf("auth[%d] = %q, want %q", i, a, "Bearer secret")
		}
	}
}
