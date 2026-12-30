package storage

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHasTBXScheme(t *testing.T) {
	assert.True(t, HasTBXScheme("tbx://default"))
	assert.True(t, HasTBXScheme("TBX://default/a.tif"))
	assert.True(t, HasTBXScheme("TbX://"))
	assert.False(t, HasTBXScheme("tbx:/default"))
	assert.False(t, HasTBXScheme("s3://bucket/key"))
	assert.False(t, HasTBXScheme("default:key"))
	assert.False(t, HasTBXScheme(""))
}

func TestParseTBXURI(t *testing.T) {
	for _, tc := range []struct {
		name     string
		uri      string
		wantSlug string
		wantPath string
		wantErr  string
	}{
		{name: "simple", uri: "tbx://results/2026/mosaic.tif", wantSlug: "results", wantPath: "2026/mosaic.tif"},
		{name: "case insensitive scheme", uri: "TBX://default/scene.tif", wantSlug: "default", wantPath: "scene.tif"},
		{name: "percent decoded space", uri: "tbx://results/runs/a%20b.tif", wantSlug: "results", wantPath: "runs/a b.tif"},
		{name: "percent decoded unicode", uri: "tbx://results/data/%C3%A4.json", wantSlug: "results", wantPath: "data/ä.json"},
		{name: "colon and equals in key", uri: "tbx://results/year=2026/2026-12-21T10:00:00Z.tif", wantSlug: "results", wantPath: "year=2026/2026-12-21T10:00:00Z.tif"},
		{name: "wrong scheme", uri: "s3://results/a.tif", wantErr: "must start with"},
		{name: "missing path", uri: "tbx://results", wantErr: "missing object path"},
		{name: "root slash only", uri: "tbx://results/", wantErr: "missing object path"},
		{name: "trailing slash", uri: "tbx://results/dir/", wantErr: "must not end with '/'"},
		{name: "empty segment", uri: "tbx://results/a//b.tif", wantErr: "empty segments"},
		{name: "dot segment", uri: "tbx://results/./a.tif", wantErr: "'.' or '..'"},
		{name: "parent segment", uri: "tbx://results/a/../b.tif", wantErr: "'.' or '..'"},
		{name: "encoded parent segment", uri: "tbx://results/%2e%2e/b.tif", wantErr: "'.' or '..'"},
		{name: "encoded slash", uri: "tbx://results/a%2fb.tif", wantErr: "path separators"},
		{name: "encoded backslash", uri: "tbx://results/a%5cb.tif", wantErr: "path separators"},
		{name: "raw backslash", uri: `tbx://results/a\b.tif`, wantErr: "backslashes"},
		{name: "query string", uri: "tbx://results/a.tif?version=1", wantErr: "query strings"},
		{name: "fragment", uri: "tbx://results/a.tif#frag", wantErr: "fragments"},
		{name: "userinfo", uri: "tbx://user@results/a.tif", wantErr: "userinfo"},
		{name: "newline control char", uri: "tbx://results/a\nb.tif", wantErr: "control characters"},
		{name: "encoded nul control char", uri: "tbx://results/a%00b.tif", wantErr: "control characters"},
		{name: "invalid utf-8 percent encoding", uri: "tbx://results/%ff%fe.tif", wantErr: "valid UTF-8"},
		{name: "invalid slug", uri: "tbx://bad_slug/a.tif", wantErr: "slug must be"},
		{name: "too long path", uri: "tbx://results/" + strings.Repeat("a", 4097), wantErr: "exceeds 4096 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug, objectPath, err := ParseTBXURI(tc.uri)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantSlug, slug)
			assert.Equal(t, tc.wantPath, objectPath)
		})
	}
}

func TestParseTBXLocationURI(t *testing.T) {
	for _, tc := range []struct {
		name       string
		uri        string
		wantSlug   string
		wantPrefix string
		wantErr    string
	}{
		{name: "root", uri: "tbx://default", wantSlug: "default", wantPrefix: ""},
		{name: "root trailing slash", uri: "tbx://default/", wantSlug: "default", wantPrefix: ""},
		{name: "folder prefix", uri: "tbx://default/2026/runs/", wantSlug: "default", wantPrefix: "2026/runs/"},
		{name: "object or prefix without trailing slash", uri: "tbx://default/2026/runs", wantSlug: "default", wantPrefix: "2026/runs"},
		{name: "percent decoded folder", uri: "tbx://default/my%20folder/", wantSlug: "default", wantPrefix: "my folder/"},
		{name: "case insensitive scheme", uri: "TbX://Results/sub/", wantSlug: "Results", wantPrefix: "sub/"},
		{name: "double slash", uri: "tbx://default//sub/", wantErr: "empty segments"},
		{name: "query rejected", uri: "tbx://default/sub/?a=1", wantErr: "query strings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug, prefix, err := ParseTBXLocationURI(tc.uri)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantSlug, slug)
			assert.Equal(t, tc.wantPrefix, prefix)
		})
	}
}

func TestFormatTBXURI(t *testing.T) {
	uri, err := FormatTBXURI("results", "runs/2026/a b.tif")
	require.NoError(t, err)
	assert.Equal(t, "tbx://results/runs/2026/a%20b.tif", uri)

	slug, decoded, err := ParseTBXURI(uri)
	require.NoError(t, err)
	assert.Equal(t, "results", slug)
	assert.Equal(t, "runs/2026/a b.tif", decoded)

	for _, tc := range []struct {
		name string
		slug string
		path string
	}{
		{"invalid slug", "bad_slug", "a.tif"},
		{"empty path", "results", ""},
		{"leading slash", "results", "/a.tif"},
		{"trailing slash", "results", "dir/"},
		{"parent segment", "results", "a/../b.tif"},
		{"backslash", "results", `a\b.tif`},
		{"control char", "results", "a\tb.tif"},
		{"invalid utf8", "results", "dir/\xff\xfe.tif"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FormatTBXURI(tc.slug, tc.path)
			require.Error(t, err)
		})
	}
}
