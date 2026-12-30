package storage

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// TBXScheme is the canonical URI scheme for Tilebox storage locations and objects.
const TBXScheme = "tbx://"

const maxObjectPathBytes = 4096

var locationSlugPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}$`)

// ValidLocationSlug reports whether slug is a valid Tilebox storage location slug
// (1 to 100 ASCII letters, digits, or hyphens).
func ValidLocationSlug(slug string) bool {
	return locationSlugPattern.MatchString(slug)
}

// HasTBXScheme reports whether s starts with the "tbx://" scheme (case-insensitive).
// It only checks the prefix; pass the string to ParseTBXURI or ParseTBXLocationURI to validate it.
func HasTBXScheme(s string) bool {
	return len(s) >= len(TBXScheme) && strings.EqualFold(s[:len(TBXScheme)], TBXScheme)
}

// ParseTBXURI parses a canonical or percent-encoded object URI ("tbx://<slug>/<path>").
// The scheme is matched case-insensitively. Queries, fragments, userinfo, backslashes, control
// characters, empty segments, leading or trailing slashes, and "." or ".." segments are rejected.
func ParseTBXURI(uri string) (string, string, error) {
	return parseTBXRaw(uri, false)
}

// ParseTBXLocationURI parses a location or prefix URI ("tbx://<slug>", "tbx://<slug>/",
// "tbx://<slug>/<path>", or "tbx://<slug>/<prefix>/").
// For location roots ("tbx://<slug>" or "tbx://<slug>/"), prefix is "".
// For non-empty paths, a trailing "/" is preserved in prefix.
func ParseTBXLocationURI(uri string) (string, string, error) {
	return parseTBXRaw(uri, true)
}

// FormatTBXURI builds a canonical percent-encoded "tbx://<slug>/<path>" object URI.
func FormatTBXURI(slug, objectPath string) (string, error) {
	if !locationSlugPattern.MatchString(slug) {
		return "", fmt.Errorf("invalid storage location slug %q: must be 1-100 ASCII letters, digits, or hyphens", slug)
	}
	if err := validateDecodedObjectPath(objectPath); err != nil {
		return "", fmt.Errorf("invalid object path %q: %w", objectPath, err)
	}
	segments := strings.Split(objectPath, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return TBXScheme + slug + "/" + strings.Join(segments, "/"), nil
}

func parseTBXRaw(uri string, allowEmptyOrTrailingSlash bool) (string, string, error) {
	if !HasTBXScheme(uri) {
		return "", "", fmt.Errorf("invalid tbx URI %q: must start with %q", uri, TBXScheme)
	}
	rest := uri[len(TBXScheme):]
	if err := rejectForbiddenURIChars(rest); err != nil {
		return "", "", fmt.Errorf("invalid tbx URI %q: %w", uri, err)
	}

	slug, rawPath, hasSlash := strings.Cut(rest, "/")
	if strings.ContainsRune(slug, '@') {
		return "", "", fmt.Errorf("invalid tbx URI %q: userinfo is not allowed", uri)
	}
	if !locationSlugPattern.MatchString(slug) {
		return "", "", fmt.Errorf("invalid tbx URI %q: slug must be 1-100 ASCII letters, digits, or hyphens", uri)
	}
	if !hasSlash || rawPath == "" {
		if !allowEmptyOrTrailingSlash {
			return "", "", fmt.Errorf("invalid tbx URI %q: missing object path", uri)
		}
		return slug, "", nil
	}

	trailingSlash := strings.HasSuffix(rawPath, "/")
	if trailingSlash && !allowEmptyOrTrailingSlash {
		return "", "", fmt.Errorf("invalid tbx URI %q: object path must not end with '/'", uri)
	}
	if strings.HasPrefix(rawPath, "/") || strings.Contains(rawPath, "//") {
		return "", "", fmt.Errorf("invalid tbx URI %q: object path must not contain empty segments", uri)
	}

	trimmed := strings.TrimSuffix(rawPath, "/")
	rawSegments := strings.Split(trimmed, "/")
	decodedSegments := make([]string, len(rawSegments))
	for i, seg := range rawSegments {
		decoded, err := url.PathUnescape(seg)
		if err != nil {
			return "", "", fmt.Errorf("invalid tbx URI %q: invalid percent-encoding: %w", uri, err)
		}
		if !utf8.ValidString(decoded) {
			return "", "", fmt.Errorf("invalid tbx URI %q: path must be valid UTF-8", uri)
		}
		if strings.ContainsAny(decoded, `/\`) {
			return "", "", fmt.Errorf("invalid tbx URI %q: path segment must not contain path separators", uri)
		}
		if hasControlChar(decoded) {
			return "", "", fmt.Errorf("invalid tbx URI %q: path must not contain control characters", uri)
		}
		if decoded == "." || decoded == ".." {
			return "", "", fmt.Errorf("invalid tbx URI %q: path must not contain '.' or '..' segments", uri)
		}
		decodedSegments[i] = decoded
	}

	decodedPath := strings.Join(decodedSegments, "/")
	if trailingSlash {
		decodedPath += "/"
	}
	if len(decodedPath) > maxObjectPathBytes {
		return "", "", fmt.Errorf("invalid tbx URI %q: path exceeds %d bytes", uri, maxObjectPathBytes)
	}
	return slug, decodedPath, nil
}

func validateDecodedObjectPath(p string) error {
	if p == "" {
		return errors.New("path cannot be empty")
	}
	if !utf8.ValidString(p) {
		return errors.New("path must be valid UTF-8")
	}
	if len(p) > maxObjectPathBytes {
		return fmt.Errorf("path exceeds %d bytes", maxObjectPathBytes)
	}
	if strings.ContainsRune(p, '\\') {
		return errors.New("path must not contain backslashes")
	}
	if hasControlChar(p) {
		return errors.New("path must not contain control characters")
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("path must not start with '/'")
	}
	if strings.HasSuffix(p, "/") {
		return errors.New("path must not end with '/'")
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" {
			return errors.New("path must not contain empty segments")
		}
		if seg == "." || seg == ".." {
			return errors.New("path must not contain '.' or '..' segments")
		}
	}
	return nil
}

func rejectForbiddenURIChars(s string) error {
	for i := range len(s) {
		c := s[i]
		switch {
		case c == '?':
			return errors.New("query strings are not allowed")
		case c == '#':
			return errors.New("fragments are not allowed")
		case c == '\\':
			return errors.New("backslashes are not allowed")
		case c < 0x20 || c == 0x7f:
			return errors.New("control characters are not allowed")
		}
	}
	return nil
}

func hasControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
