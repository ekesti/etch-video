package media

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// Source identifies a media input by local filesystem path or network URL.
// Set either Path or URL (if both are set, URL takes precedence only when
// Path is empty; callers should normally use FromFile, FromURL, or ParseSource).
type Source struct {
	Path    string
	URL     string
	Headers map[string]string
}

// FromFile creates a Source pointing to a local filesystem path.
func FromFile(path string) Source {
	return Source{Path: path}
}

// FromURL creates a Source pointing to a media URL (e.g. https://, http://, file://).
func FromURL(rawURL string) Source {
	return Source{URL: rawURL}
}

// ParseSource classifies raw as either a URL (when it contains a valid scheme
// like "http://", "https://", "file://", or "rtsp://") or a local file path.
// Windows drive paths such as "C:\video.mp4" or "C:/video.mp4" are treated as
// local file paths, not URL schemes.
func ParseSource(raw string) Source {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Source{}
	}
	if hasURIScheme(trimmed) {
		return Source{URL: trimmed}
	}
	return Source{Path: trimmed}
}

func hasURIScheme(s string) bool {
	idx := strings.Index(s, "://")
	if idx < 2 {
		// Rejects single-letter Windows drive prefixes like "C://" as well as empty schemes.
		return false
	}
	scheme := s[:idx]
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return false
			}
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// IsZero reports whether neither Path nor URL is set.
func (s Source) IsZero() bool {
	return strings.TrimSpace(s.Path) == "" && strings.TrimSpace(s.URL) == ""
}

// IsFile reports whether s refers to a local file path (not a network URL).
func (s Source) IsFile() bool {
	if strings.TrimSpace(s.Path) != "" {
		return true
	}
	u := strings.TrimSpace(s.URL)
	return strings.HasPrefix(strings.ToLower(u), "file://")
}

// IsURL reports whether s refers to a URL with a scheme.
func (s Source) IsURL() bool {
	return strings.TrimSpace(s.URL) != ""
}

// String returns the primary path or URL string of s.
func (s Source) String() string {
	if p := strings.TrimSpace(s.Path); p != "" {
		return p
	}
	return strings.TrimSpace(s.URL)
}

// Validate verifies that s contains a non-empty, syntactically valid file path
// or URL.
func (s Source) Validate() error {
	if s.IsZero() {
		return &Error{Op: "validate", Err: ErrInvalidSource}
	}
	if p := strings.TrimSpace(s.Path); p != "" {
		return nil
	}
	rawURL := strings.TrimSpace(s.URL)
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" {
		return &Error{Op: "validate", Source: rawURL, Err: ErrInvalidSource}
	}
	if !strings.EqualFold(u.Scheme, "file") && u.Host == "" && u.Opaque == "" {
		return &Error{Op: "validate", Source: rawURL, Err: ErrInvalidSource}
	}
	return nil
}

// ResolvedURI converts s into a canonical URI string suitable for engines that
// consume URIs (such as GStreamer playbin or AVURLAsset). Local paths are
// resolved to absolute paths and percent-encoded as file:// URIs.
func (s Source) ResolvedURI() (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	if p := strings.TrimSpace(s.Path); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", &Error{Op: "resolve", Source: p, Err: fmt.Errorf("%w: %v", ErrInvalidSource, err)}
		}
		slashed := filepath.ToSlash(abs)
		if !strings.HasPrefix(slashed, "/") {
			slashed = "/" + slashed
		}
		u := url.URL{Scheme: "file", Path: slashed}
		return u.String(), nil
	}
	return strings.TrimSpace(s.URL), nil
}

// IsVideoPath reports whether path has a common local video file extension.
// Network URLs return false.
func IsVideoPath(path string) bool {
	if strings.Contains(path, "://") {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov", ".webm", ".mkv", ".avi", ".wmv", ".ts", ".m2ts", ".ogv", ".flv", ".3gp":
		return true
	default:
		return false
	}
}
