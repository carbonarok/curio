package curator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// tracking parameters that say how someone arrived, not which article it is.
var tracking = map[string]bool{
	"fbclid": true, "gclid": true, "mc_cid": true, "mc_eid": true, "ref_src": true, "igshid": true,
}

// Normalize returns the link to show (fragment and tracking parameters
// removed), the key two links to the same article share (also ignoring the
// scheme, "www." and a trailing slash), and the site's domain.
func Normalize(raw string) (clean, key, domain string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", "", fmt.Errorf("not a web link: %q", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || !strings.Contains(host, ".") {
		return "", "", "", fmt.Errorf("no host in %q", raw)
	}
	u.Fragment = ""
	u.RawFragment = ""
	u.Host = strings.ToLower(u.Host)
	q := u.Query()
	for k := range q {
		if strings.HasPrefix(strings.ToLower(k), "utm_") || tracking[strings.ToLower(k)] {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	clean = u.String()

	domain = strings.TrimPrefix(host, "www.")
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	key = domain + path
	if u.RawQuery != "" {
		key += "?" + u.RawQuery
	}
	return clean, key, domain, nil
}

// Checker visits links to catch the ones that lead nowhere.
type Checker struct {
	Client      *http.Client
	Concurrency int
}

// NewChecker returns a Checker with sensible timeouts.
func NewChecker() Checker {
	return Checker{Client: &http.Client{Timeout: 20 * time.Second}, Concurrency: 5}
}

// Gone reports, for each link, why it definitely leads nowhere ("" if it may
// be fine). Only a missing host or a 404/410 count: plenty of real articles
// refuse robots (403), rate-limit (429) or have a bad moment (5xx), and those
// stay.
func (c Checker) Gone(ctx context.Context, links []string) []string {
	reasons := make([]string, len(links))
	if c.Client == nil {
		return reasons
	}
	n := max(c.Concurrency, 1)
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	for i, link := range links {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			reasons[i] = c.gone(ctx, link)
		}()
	}
	wg.Wait()
	return reasons
}

func (c Checker) gone(ctx context.Context, link string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return "bad link"
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; curio/1.0; link check)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
	resp, err := c.Client.Do(req)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return "no such site"
		}
		return ""
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return fmt.Sprintf("page not found (%d)", resp.StatusCode)
	}
	return ""
}
