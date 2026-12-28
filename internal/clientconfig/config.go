// Package clientconfig tracks resolved HTTP(S) connection metadata for clients created by client.New
// so downstream packages such as workflows/v1 can auto-configure Tilebox telemetry without changing
// client.New's *connect.Client return type.
package clientconfig

import (
	"runtime"
	"sync"
	"weak"

	"connectrpc.com/connect/v2"
)

// TelemetryEndpoint holds the resolved HTTP(S) base URL and API key of a client created by client.New.
type TelemetryEndpoint struct {
	URL    string
	APIKey string
}

var (
	mu        sync.RWMutex
	endpoints = make(map[weak.Pointer[connect.Client]]TelemetryEndpoint)
)

// Register associates endpoint with rpcClient without preventing rpcClient from being garbage collected.
func Register(rpcClient *connect.Client, endpoint TelemetryEndpoint) {
	if rpcClient == nil {
		return
	}
	key := weak.Make(rpcClient)
	mu.Lock()
	endpoints[key] = endpoint
	mu.Unlock()
	runtime.AddCleanup(rpcClient, unregister, key)
}

// Lookup returns the TelemetryEndpoint registered for rpcClient, if any.
func Lookup(rpcClient *connect.Client) (TelemetryEndpoint, bool) {
	if rpcClient == nil {
		return TelemetryEndpoint{}, false
	}
	mu.RLock()
	endpoint, ok := endpoints[weak.Make(rpcClient)]
	mu.RUnlock()
	return endpoint, ok
}

func unregister(key weak.Pointer[connect.Client]) {
	mu.Lock()
	delete(endpoints, key)
	mu.Unlock()
}
