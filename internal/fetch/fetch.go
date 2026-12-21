// Package fetch retrieves remote feeds and pages safely: bounded size, bounded time,
// and (unless allowed) no connections to private or loopback addresses.
package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxBody is the most a page or any other response may be, after decompression. A feed that someone follows may be
// larger: a blog that keeps every post whole in one file reaches several megabytes (one with 250 posts is 8 MB). Only
// the calls that ask for it (GetFeed, GetFeedIf), for an address the owner chose to follow, accept up to maxFeedBody,
// and then only for a response that says it is a feed: what a stranger's page, Webmention or actor makes the server
// fetch stays at maxBody.
const (
	maxBody     = 5 << 20
	maxFeedBody = 16 << 20
)

// isFeedType is true for the content types feeds are served as.
func isFeedType(ct string) bool {
	mt, _, _ := mime.ParseMediaType(ct)
	switch strings.ToLower(mt) {
	case "application/rss+xml", "application/atom+xml", "application/xml", "text/xml", "application/feed+json", "application/rdf+xml":
		return true
	}
	return false
}

// StatusError is returned when a server answers with a non-200 status.
type StatusError struct {
	Code       int
	Op, Status string
	RetryAfter time.Duration // what the server asked for in Retry-After, or 0
}

func (e *StatusError) Error() string { return e.Op + ": " + e.Status }

// IsGone reports whether err means the resource is gone (404 or 410).
func IsGone(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && (se.Code == http.StatusGone || se.Code == http.StatusNotFound)
}

type Client struct{ http *http.Client }

// New returns a client. With allowPrivate false, connections to loopback, private and
// link-local addresses are refused (SSRF guard); dev setups pass true.
func New(allowPrivate bool) *Client {
	d := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{
		Proxy: nil, // a proxy would bypass the address guard
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var ips []net.IP
			if host == "localhost" || strings.HasSuffix(host, ".localhost") { // RFC 6761
				ips = []net.IP{net.IPv4(127, 0, 0, 1)}
			} else if ip := net.ParseIP(host); ip != nil {
				ips = []net.IP{ip}
			} else {
				as, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				for _, a := range as {
					ips = append(ips, a.IP)
				}
			}
			for _, ip := range ips {
				if !allowPrivate && isPrivate(ip) {
					continue
				}
				return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			return nil, fmt.Errorf("refusing to connect to %s: private address", host)
		},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        20,
		IdleConnTimeout:     60 * time.Second,
	}
	return &Client{http: &http.Client{
		Transport: tr,
		Timeout:   20 * time.Second,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if t, ok := r.Context().Value(trailKey{}).(*trail); ok {
				t.hops++
				if r.Response == nil || (r.Response.StatusCode != http.StatusMovedPermanently && r.Response.StatusCode != http.StatusPermanentRedirect) {
					t.permanent = false
				}
			}
			return nil
		},
	}}
}

func isPrivate(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	for _, n := range notPublic {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// notPublic are ranges that are not the public internet and that IsPrivate does not cover: "this network", the shared
// address space of carrier-grade NAT (which VPNs such as Tailscale use), the protocol assignments, benchmarking, the
// reserved class E and broadcast, and the IPv6 prefixes that map to IPv4 (an address there is the IPv4 one it embeds).
var notPublic = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001:db8::/32"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// Result is a fetched document.
type Result struct {
	Header      http.Header
	Body        []byte
	ContentType string
	URL         string // final URL after redirects
	// Moved is set when the address was redirected, and every redirect on the way was permanent
	// (301 or 308): the document now lives at URL, and a subscription should say so.
	Moved bool
	// NotModified is set when a conditional request was answered 304: the copy the caller has is current.
	NotModified bool
}

// trail records the redirects of one request.
type trail struct {
	hops      int
	permanent bool
}

type trailKey struct{}

const defaultAccept = "application/rss+xml, application/atom+xml;q=0.95, application/xml;q=0.9, text/html;q=0.8, */*;q=0.5"

func (c *Client) Get(ctx context.Context, rawurl string) (*Result, error) {
	return c.GetAs(ctx, rawurl, defaultAccept)
}

// GetAs is Get with an explicit Accept header, for asking a URL for one particular representation.
func (c *Client) GetAs(ctx context.Context, rawurl, accept string) (*Result, error) {
	return c.get(ctx, rawurl, accept, "", "", nil, false)
}

// GetFeed is Get for a feed or a page that may name one, at an address someone chose to follow: the answer may be
// up to maxFeedBody if it is served as a feed.
func (c *Client) GetFeed(ctx context.Context, rawurl string) (*Result, error) {
	return c.get(ctx, rawurl, defaultAccept, "", "", nil, true)
}

// GetSigned is GetAs for a server that only answers a signed request (Mastodon's "authorized fetch"): sign is called
// with the request, before it is sent, to add the signature.
func (c *Client) GetSigned(ctx context.Context, rawurl, accept string, sign func(*http.Request) error) (*Result, error) {
	return c.get(ctx, rawurl, accept, "", "", sign, false)
}

// GetIf asks for the document only if it changed since the copy that came with etag and lastModified. When
// it did not, the result has NotModified set and no body.
func (c *Client) GetIf(ctx context.Context, rawurl, etag, lastModified string) (*Result, error) {
	return c.get(ctx, rawurl, defaultAccept, etag, lastModified, nil, false)
}

// GetFeedIf is GetIf for a followed feed, with the larger limit of GetFeed.
func (c *Client) GetFeedIf(ctx context.Context, rawurl, etag, lastModified string) (*Result, error) {
	return c.get(ctx, rawurl, defaultAccept, etag, lastModified, nil, true)
}

// retryAfter reads a Retry-After header, in seconds or as a date.
func retryAfter(v string, now time.Time) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func (c *Client) get(ctx context.Context, rawurl, accept, etag, lastModified string, sign func(*http.Request) error, feed bool) (*Result, error) {
	u, err := url.Parse(rawurl)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("not a http(s) URL: %q", rawurl)
	}
	tr := &trail{permanent: true}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, trailKey{}, tr), "GET", u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Weft/0.1 (+https://weftseed.com)")
	req.Header.Set("Accept", accept)
	if sign != nil {
		if err := sign(req); err != nil {
			return nil, err
		}
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastModified != "" {
		req.Header.Set("If-Modified-Since", lastModified)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && (etag != "" || lastModified != "") {
		return &Result{Header: resp.Header, URL: resp.Request.URL.String(), NotModified: true}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: resp.StatusCode, Op: "GET " + rawurl, Status: resp.Status,
			RetryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	limit := int64(maxBody)
	if feed && isFeedType(resp.Header.Get("Content-Type")) {
		limit = maxFeedBody
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errors.New("response too large")
	}
	return &Result{Header: resp.Header, Body: body, ContentType: resp.Header.Get("Content-Type"), URL: resp.Request.URL.String(),
		Moved: tr.hops > 0 && tr.permanent}, nil
}

var (
	linkTag = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	attrRE  = regexp.MustCompile(`(?is)([a-z-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

// FindFeedLink returns the feed URL advertised by an HTML page, resolved against base: an RSS feed if
// the page offers one, otherwise an Atom feed.
func FindFeedLink(page []byte, base string) (string, bool) {
	for _, typ := range []string{"application/rss+xml", "application/atom+xml"} {
		if h, ok := findLinkOfType(page, base, typ); ok {
			return h, true
		}
	}
	return "", false
}

func findLinkOfType(page []byte, base, typ string) (string, bool) {
	b, err := url.Parse(base)
	if err != nil {
		return "", false
	}
	for _, tag := range linkTag.FindAll(page, -1) {
		attrs := map[string]string{}
		for _, m := range attrRE.FindAllSubmatch(tag, -1) {
			v := string(m[2])
			if v == "" {
				v = string(m[3])
			}
			attrs[strings.ToLower(string(m[1]))] = v
		}
		if strings.EqualFold(attrs["type"], typ) && strings.Contains(strings.ToLower(attrs["rel"]), "alternate") && attrs["href"] != "" {
			if h, err := b.Parse(htmlUnescape(attrs["href"])); err == nil {
				return h.String(), true
			}
		}
	}
	return "", false
}

func htmlUnescape(s string) string {
	return strings.NewReplacer("&amp;", "&", "&#38;", "&", "&quot;", `"`, "&#39;", "'").Replace(s)
}

// LooksLikeHTML reports whether the document is an HTML page rather than a feed.
func (r *Result) LooksLikeHTML() bool {
	if strings.Contains(strings.ToLower(r.ContentType), "html") {
		return true
	}
	head := strings.ToLower(string(r.Body[:min(len(r.Body), 512)]))
	return strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html")
}

// Stream returns a client for transfers that take long (moving an account): the same address guard, no overall
// timeout (the request's context ends it), and no following of redirects.
func (c *Client) Stream() *http.Client {
	cp := *c.http
	cp.Timeout = 0
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}

// PostForm sends an application/x-www-form-urlencoded POST and returns the status code.
// Any 2xx status counts as success to the caller; the body is discarded.
func (c *Client) PostForm(ctx context.Context, rawurl string, form url.Values) (int, error) {
	u, err := url.Parse(rawurl)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return 0, fmt.Errorf("not a http(s) URL: %q", rawurl)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Weft/0.1 (+https://weftseed.com)")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, nil
}

// Send sends a request the caller built, through the same address guard and time limits, and returns the status. The
// caller sets the headers (a signature, for one) and the body; the answer's body is discarded.
func (c *Client) Send(req *http.Request) (int, error) {
	if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Host == "" {
		return 0, fmt.Errorf("not a http(s) URL: %q", req.URL)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, nil
}

var linkHeader = regexp.MustCompile(`<([^>]*)>([^,<]*)`)
var relParam = regexp.MustCompile(`(?i)rel\s*=\s*(?:"([^"]*)"|([^\s;,]+))`)

func hasRel(rels, want string) bool {
	for _, r := range strings.Fields(strings.ToLower(rels)) {
		if r == want {
			return true
		}
	}
	return false
}

// FindRel returns the first URL with the given rel, looking at Link headers first, then at
// <link> and <a> tags in the page. The result is resolved against base.
func (r *Result) FindRel(rel string) (string, bool) {
	b, err := url.Parse(r.URL)
	if err != nil {
		return "", false
	}
	for _, h := range r.Header.Values("Link") {
		for _, m := range linkHeader.FindAllStringSubmatch(h, -1) {
			pm := relParam.FindStringSubmatch(m[2])
			if pm == nil {
				continue
			}
			rels := pm[1]
			if rels == "" {
				rels = pm[2]
			}
			if hasRel(rels, rel) {
				if u, err := b.Parse(m[1]); err == nil {
					return u.String(), true
				}
			}
		}
	}
	for _, tag := range tagRE.FindAll(r.Body, -1) {
		attrs := map[string]string{}
		for _, m := range attrRE.FindAllSubmatch(tag, -1) {
			v := string(m[2])
			if v == "" {
				v = string(m[3])
			}
			attrs[strings.ToLower(string(m[1]))] = v
		}
		if hasRel(attrs["rel"], rel) {
			if href, ok := attrs["href"]; ok {
				if u, err := b.Parse(htmlUnescape(href)); err == nil {
					return u.String(), true
				}
			}
		}
	}
	return "", false
}

var tagRE = regexp.MustCompile(`(?is)<(?:link|a)\b[^>]*>`)

// Do sends a request the caller built, through the same address guard and time limits, and returns the status and the
// start of the answer's body (at most 1 MB). It is for programs' own APIs, which answer in JSON.
func (c *Client) Do(req *http.Request) (int, []byte, error) {
	if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Host == "" {
		return 0, nil, fmt.Errorf("not a http(s) URL: %q", req.URL)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}
