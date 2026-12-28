package pipe

import (
	"bytes"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// One end-to-end test: Serve binds fixed ports, so it can run only once at a time.
func TestPipe(t *testing.T) {
	if c, err := net.Dial("tcp", "127.0.0.1:7070"); err == nil {
		c.Close()
		t.Skip("port 7070 is in use on this machine")
	}
	r1, w1 := io.Pipe()
	r2, w2 := io.Pipe()
	k, err := NewKernel(r1, w2)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- Serve(r2, w1) }()
	select {
	case <-k.Ready:
	case err := <-served:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	go http.Serve(k.API, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) }))
	go func() { // proxy side: echo after the client half-closes
		for {
			c, err := k.Proxy.Accept()
			if err != nil {
				return
			}
			go func() {
				data, _ := io.ReadAll(c)
				c.Write(data)
				c.Close()
			}()
		}
	}()
	big := make([]byte, 3<<20) // far larger than one flow-control window
	rand.Read(big)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			res, err := http.Post("http://127.0.0.1:7070/", "", bytes.NewReader(big))
			if err != nil {
				t.Error(err)
				return
			}
			got, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if !bytes.Equal(got, big) {
				t.Errorf("api: got %d bytes back", len(got))
			}
		})
		wg.Go(func() {
			c, err := net.Dial("tcp", "127.0.0.1:7071")
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			c.Write(big[:100_000])
			c.(*net.TCPConn).CloseWrite()
			got, _ := io.ReadAll(c)
			if !bytes.Equal(got, big[:100_000]) {
				t.Errorf("proxy: got %d bytes back", len(got))
			}
		})
	}
	wg.Wait()
	k.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("pipe outlived the kernel")
	}
}
