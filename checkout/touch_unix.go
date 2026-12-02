//go:build !windows

package checkout

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"time"
)

func dialTouch(ctx context.Context, socket string, deadline time.Time) (touchConn, error) {
	if !filepath.IsAbs(socket) {
		return nil, os.ErrInvalid
	}
	dialer := net.Dialer{Deadline: deadline}
	return dialer.DialContext(ctx, "unix", socket)
}
