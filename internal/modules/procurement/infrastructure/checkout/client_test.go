package checkout

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	pc "github.com/dujiao-next/internal/modules/procurement/contract"
)

func TestPreviewUnixSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quote.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		var req map[string]any
		if err := json.NewDecoder(conn).Decode(&req); err != nil {
			done <- err
			return
		}
		if req["trace"] != "test" || req["wallet"] != float64(3) || req["minor"] != float64(500) {
			t.Errorf("invalid request %+v", req)
		}
		_, err = conn.Write([]byte(`{"id":"sample","network":"BEP20","asset":"USDT","amount":"5.00","expires_at":"2099-01-01T00:00:00.000Z"}`))
		done <- err
	}()
	result, err := (Client{Socket: path}).Preview(ctx, pc.TopupPreviewRequest{TraceID: "test", WalletID: 3, Minor: 500})
	if err != nil || result.ID != "sample" || result.ExpiresAt.Year() != 2099 {
		t.Fatal(result, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
