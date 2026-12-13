package relay

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
)

type closeWriter interface {
	CloseWrite() error
}

func halfCloseWrite(c io.Writer) {
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
}

// tunnelTCP relays a CONNECT tunnel. EOF in one direction half-closes the
// other side so request/response protocols that rely on FIN keep working. Both
// connections are closed when the two copy loops finish or either side errors.
func tunnelTCP(client net.Conn, clientR io.Reader, upstream net.Conn, upstreamR io.Reader) (toUpstream, toClient int64) {
	var (
		once     sync.Once
		toUp     atomic.Int64
		toDown   atomic.Int64
		done     = make(chan struct{}, 2)
		closeAll = func() {
			once.Do(func() {
				client.Close()
				upstream.Close()
			})
		}
	)

	go func() {
		n, err := io.Copy(upstream, clientR)
		toUp.Store(n)
		if err != nil {
			closeAll()
		} else {
			halfCloseWrite(upstream)
		}
		done <- struct{}{}
	}()
	go func() {
		n, err := io.Copy(client, upstreamR)
		toDown.Store(n)
		if err != nil {
			closeAll()
		} else {
			halfCloseWrite(client)
		}
		done <- struct{}{}
	}()

	<-done
	<-done
	closeAll()
	return toUp.Load(), toDown.Load()
}

// tunnelStreams relays a pair of opaque streams (used for HTTP 101 upgrades,
// where go's transport exposes the connection as resp.Body).
func tunnelStreams(client io.ReadWriteCloser, clientR io.Reader, upstream io.ReadWriteCloser, upstreamR io.Reader) (toUpstream, toClient int64) {
	var (
		once     sync.Once
		toUp     atomic.Int64
		toDown   atomic.Int64
		done     = make(chan struct{}, 2)
		closeAll = func() {
			once.Do(func() {
				client.Close()
				upstream.Close()
			})
		}
	)
	go func() {
		n, _ := io.Copy(upstream, clientR)
		toUp.Store(n)
		closeAll()
		done <- struct{}{}
	}()
	go func() {
		n, _ := io.Copy(client, upstreamR)
		toDown.Store(n)
		closeAll()
		done <- struct{}{}
	}()
	<-done
	<-done
	return toUp.Load(), toDown.Load()
}
