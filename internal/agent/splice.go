package agent

import (
	"context"
	"io"
	"net"
)

// Each send consumes exactly n bytes or returns an error. write reports how
// many bytes reached the destination, including when a partial write fails.
type sendStreamChunk func(n int, write func(int) (int, error)) error

func (l *forwardLimit) copyTunnelStream(ctx context.Context, dst, src net.Conn) error {
	handled, err := spliceStream(dst, src, func(n int, write func(int) (int, error)) error {
		if err := l.wait(ctx, n); err != nil {
			return err
		}
		written, err := write(n)
		if err == nil && written != n {
			return io.ErrShortWrite
		}
		return err
	})
	if handled {
		return err
	}
	// The standard library may also splice a pair of TCP sockets, outside
	// our pipe budget. Use buffered I/O after this path has declined.
	return l.copy(ctx, dst, src)
}
