//go:build !linux

package guest

import (
	"context"
	"errors"

	"github.com/Danutu89/safepit/internal/proto"
)

var errSystemSyncUnsupported = errors.New("guest: system sync is only supported on linux")

// applySystemSync is unreachable outside Linux in practice: System is only set
// in init mode, which is Linux-only. Keep a safe stub anyway.
func applySystemSync(proto.SyncRequest) (proto.SyncResponse, error) {
	return proto.SyncResponse{}, errSystemSyncUnsupported
}

func growRootfsTo(context.Context, int64) error { return errSystemSyncUnsupported }

func trimFS(context.Context, string) (proto.TrimResponse, error) { return proto.TrimResponse{}, nil }
