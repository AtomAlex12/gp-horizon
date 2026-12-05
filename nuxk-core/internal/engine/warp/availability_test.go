package warp

import (
	"context"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/plane"
)

type packageEnd struct {
	fakeEnd
	installed bool
}

func (e *packageEnd) Installed() bool { return e.installed }

func TestQueueMissingPackageReportsInstallBeforeTransition(t *testing.T) {
	old := &fakeEnd{kind: "usque", up: true}
	next := &packageEnd{}
	m := New(old, next, plane.WarpUSQUE)
	p := &plane.Manager{Cfg: plane.Config{Apply: true}}
	if err := m.Queue(context.Background(), p, plane.WarpAWG, func() {}); err == nil || !strings.Contains(err.Error(), "AmneziaWG") {
		t.Fatalf("missing package: %v", err)
	}
	if s := m.Status(); s.Pending || s.Transport != plane.WarpUSQUE || !old.up {
		t.Fatalf("invalid transition state: %+v", s)
	}
}

func TestChangeRequiresActiveUSQUE(t *testing.T) {
	m := New(&fakeEnd{}, &fakeEnd{}, plane.WarpUSQUE)
	if err := m.change(context.Background(), &plane.Manager{}, plane.WarpAWG); err == nil || !strings.Contains(err.Error(), "запустите USQUE") {
		t.Fatalf("inactive USQUE: %v", err)
	}
}
