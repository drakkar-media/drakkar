package version

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// UpdateInfo describes the newest published release compared with this
// build.
type UpdateInfo struct {
	Current         string    `json:"current"`
	Latest          string    `json:"latest,omitempty"`
	URL             string    `json:"url,omitempty"`
	UpdateAvailable bool      `json:"updateAvailable"`
	CheckedAt       time.Time `json:"checkedAt"`
	Error           string    `json:"error,omitempty"`
}

const (
	latestReleaseURL = "https://api.github.com/repos/drakkar-media/drakkar/releases/latest"
	updateCacheTTL   = 6 * time.Hour
)

// UpdateChecker looks up the latest release on GitHub at most once per
// updateCacheTTL. It only notifies; updating stays a deliberate image pull.
type UpdateChecker struct {
	Client *http.Client
	URL    string // defaults to the project's latest-release API

	mu     sync.Mutex
	cached UpdateInfo
}

// Check returns the cached result, refreshing it when stale.
func (c *UpdateChecker) Check(ctx context.Context) UpdateInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cached.CheckedAt.IsZero() && time.Since(c.cached.CheckedAt) < updateCacheTTL {
		return c.cached
	}
	info := UpdateInfo{Current: Version, CheckedAt: time.Now().UTC()}
	latest, url, err := c.fetch(ctx)
	if err != nil {
		info.Error = err.Error()
	} else {
		info.Latest, info.URL = latest, url
		info.UpdateAvailable = newer(latest, Version)
	}
	c.cached = info
	return info
}

func (c *UpdateChecker) fetch(ctx context.Context) (tag, url string, err error) {
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	endpoint := c.URL
	if endpoint == "" {
		endpoint = latestReleaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "drakkar/"+Version)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("release lookup: HTTP %d", resp.StatusCode)
	}
	var body struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", "", err
	}
	return strings.TrimPrefix(body.TagName, "v"), body.HTMLURL, nil
}

// newer reports whether version a is greater than b (dotted numbers).
func newer(a, b string) bool {
	pa, pb := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}
