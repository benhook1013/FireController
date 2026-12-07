package instancehealth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"
)

const (
	pushTimeout     = 10 * time.Second
	pushRepeatAfter = 24 * time.Hour
	maxPushURLBytes = 512
)

var errPushConfig = errors.New("the health push URL file is unavailable, not owner-private, or not one https URL")

// Pusher posts plain-text notices to one ntfy topic URL. The URL is a
// secret: it is never logged, returned or included in errors.
type Pusher struct {
	target string
	client *http.Client
}

// LoadPusher reads one https URL from a private regular file.
func LoadPusher(path string) (*Pusher, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 || info.Size() > maxPushURLBytes {
		return nil, errPushConfig
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errPushConfig
	}
	target := strings.TrimSpace(string(raw))
	parsed, err := url.Parse(target)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(target, " \t\r\n") {
		return nil, errPushConfig
	}
	return NewPusher(target, nil), nil
}

// NewPusher is also the test seam for a loopback receiver.
func NewPusher(target string, client *http.Client) *Pusher {
	if client == nil {
		client = &http.Client{Timeout: pushTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &Pusher{target: target, client: client}
}

var errPushFailed = errors.New("health push failed")

// Send posts one notice. Errors never contain the topic URL.
func (p *Pusher) Send(ctx context.Context, title, priority, body string) error {
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.target, bytes.NewBufferString(short(body, 3000)))
	if err != nil {
		return errPushFailed
	}
	request.Header.Set("Title", short(title, 200))
	request.Header.Set("Priority", priority)
	request.Header.Set("Tags", "warning")
	request.Header.Set("Content-Type", "text/plain; charset=utf-8")
	response, err := p.client.Do(request)
	if err != nil {
		return errPushFailed
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return errPushFailed
	}
	return nil
}
