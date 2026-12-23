package driver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"
)

func TestRegisterAndOpenValidation(t *testing.T) {
	noopOpener := func(context.Context, *Session, SessionGetter) (*blob.Bucket, error) {
		return nil, errors.New("unused")
	}

	require.PanicsWithValue(t, "storage driver: provider name must not be empty", func() {
		Register("", noopOpener)
	})
	require.PanicsWithValue(t, "storage driver: opener must not be nil", func() {
		Register("test-nil-opener", nil)
	})

	const provider = "test-duplicate-provider"
	t.Cleanup(func() {
		driversMu.Lock()
		delete(drivers, provider)
		driversMu.Unlock()
	})
	Register(provider, noopOpener)
	require.PanicsWithValue(t, "storage driver: Register called twice for provider "+provider, func() {
		Register(provider, noopOpener)
	})

	_, err := Open(t.Context(), "unknown-provider", &Session{}, nil)
	require.ErrorIs(t, err, ErrNotRegistered)
	require.ErrorContains(t, err, "unknown-provider")
}
