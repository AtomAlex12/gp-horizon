package nfqws2

import (
	"context"
	"errors"
	"testing"
	"time"
)

type scopeRunner struct {
	action   string
	input    string
	err      error
	canceled bool
}

func (r *scopeRunner) ActionWithInput(ctx context.Context, action, input string) (string, error) {
	r.action, r.input = action, input
	r.canceled = ctx.Err() != nil
	return "", r.err
}

func TestDeviceScopeFinishesAfterRequestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var r scopeRunner
	if err := (&DeviceScope{runner: &r}).Apply(ctx, "selected", nil); err != nil || r.canceled {
		t.Fatalf("scope received a canceled context: %v, err=%v", r.canceled, err)
	}
}
func TestDeviceScopeSelectionReachesEngine(t *testing.T) {
	var r scopeRunner
	s := &DeviceScope{runner: &r}
	if err := s.Apply(context.Background(), "selected", []string{"12:43:BB:57:5C:EA"}); err != nil {
		t.Fatal(err)
	}
	if r.action != "apply-device-scope" || r.input != "selected\n12:43:bb:57:5c:ea\n" {
		t.Fatalf("got %q with input %q", r.action, r.input)
	}
}

func TestDeviceScopeRejectsInvalidInputBeforeEngineCall(t *testing.T) {
	for _, tt := range []struct {
		mode string
		ids  []string
	}{
		{"unknown", nil},
		{"all", []string{"12:43:bb:57:5c:ea"}},
		{"selected", []string{"not-a-mac"}},
		{"excluded", []string{"01:00:5e:00:00:fb"}},
	} {
		var r scopeRunner
		if err := (&DeviceScope{runner: &r}).Apply(context.Background(), tt.mode, tt.ids); err == nil || r.action != "" {
			t.Errorf("mode %q with %v reached engine: %q, err=%v", tt.mode, tt.ids, r.action, err)
		}
	}
}

func TestDeviceScopePropagatesApplyFailure(t *testing.T) {
	want := errors.New("native policy was not ready")
	r := scopeRunner{err: want}
	if err := (&DeviceScope{runner: &r}).Apply(context.Background(), "excluded", nil); !errors.Is(err, want) {
		t.Fatalf("got %v, want underlying apply error", err)
	}
}

type blockingStrategyRunner struct {
	fakeRunner
	entered, release chan struct{}
}

func (r blockingStrategyRunner) ActionWithInput(context.Context, string, string) (string, error) {
	close(r.entered)
	<-r.release
	return "", nil
}

type notifyingScopeRunner chan struct{}

func (r notifyingScopeRunner) ActionWithInput(context.Context, string, string) (string, error) {
	close(r)
	return "", nil
}

func TestDeviceScopeWaitsForStrategyWrite(t *testing.T) {
	ctx := context.Background()
	strategy := blockingStrategyRunner{entered: make(chan struct{}), release: make(chan struct{})}
	a := Adapter{x: &strategy}
	scope := a.DeviceScope("adapter-path", "")
	scopeCall := make(notifyingScopeRunner)
	scope.runner = scopeCall
	strategyDone, scopeDone := make(chan error, 1), make(chan error, 1)
	go func() { strategyDone <- a.ApplyStrategies(ctx, nil) }()
	<-strategy.entered
	go func() { scopeDone <- scope.ApplyHorizon(ctx, "selected", nil) }()
	select {
	case <-scopeCall:
		t.Error("device scope replaced configuration during a strategy write")
	case <-time.After(25 * time.Millisecond):
	}
	close(strategy.release)
	for _, done := range []chan error{strategyDone, scopeDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("mutation did not exit after releasing the strategy write")
		}
	}
}
