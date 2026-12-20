package control

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type countingByteReader struct {
	bytesRead atomic.Int64
	limit     int64
}

func (r *countingByteReader) Read(p []byte) (int, error) {
	if r.limit > 0 && r.bytesRead.Load() >= r.limit {
		p[0] = '\n'
		r.bytesRead.Add(1)
		return 1, nil
	}
	for i := range p {
		p[i] = 'a'
	}
	r.bytesRead.Add(int64(len(p)))
	return len(p), nil
}

func TestReadRequestLimitsBytesReadFromUnderlyingStream(t *testing.T) {
	t.Parallel()
	reader := &countingByteReader{limit: 1 << 20}
	_, err := readRequest(reader)
	if err == nil {
		t.Fatal("readRequest accepted unbounded non-delimited stream")
	}
	if got := reader.bytesRead.Load(); got > maximumMessageSize+1 {
		t.Fatalf("readRequest read %d bytes from unbounded stream, want at most %d", got, maximumMessageSize+1)
	}
}

func TestServerEnforcesConnectionReadDeadline(t *testing.T) {
	t.Parallel()
	serverConn, clientConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	server, err := NewServer(&singleConnectionListener{connection: serverConn}, &testHandler{})
	if err != nil {
		t.Fatal(err)
	}
	server.readTimeout = 25 * time.Millisecond

	done := make(chan struct{})
	go func() {
		server.serveConnection(context.Background(), serverConn)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		_ = serverConn.Close()
		t.Fatal("serveConnection hung on silent peer without enforcing read deadline")
	}
}
