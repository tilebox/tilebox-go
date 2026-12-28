package clientconfig

import (
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/stretchr/testify/assert"
)

func TestRegisterAndLookup(t *testing.T) {
	rpcClient := connect.NewClient(connectinprocess.New(connect.NewServer()))
	want := TelemetryEndpoint{URL: "https://api.tilebox.com", APIKey: "secret-key"}

	_, ok := Lookup(rpcClient)
	assert.False(t, ok)

	Register(rpcClient, want)

	got, ok := Lookup(rpcClient)
	assert.True(t, ok)
	assert.Equal(t, want, got)

	_, ok = Lookup(nil)
	assert.False(t, ok)
}
