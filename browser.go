package mosaic

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// BrowserInfo describes a Cloud Browser session returned by /v1/browsers.
type BrowserInfo struct {
	ID           string            `json:"id"`
	Status       string            `json:"status"`
	CDPURL       string            `json:"cdp_url,omitempty"`
	LiveViewURL  string            `json:"live_view_url,omitempty"`
	MemoryMB     int               `json:"memory_mb,omitempty"`
	VCPU         int               `json:"vcpu,omitempty"`
	Region       string            `json:"region,omitempty"`
	ProfileID    string            `json:"profile_id,omitempty"`
	CreatedAt    string            `json:"created_at,omitempty"`
	ExpiresAt    string            `json:"expires_at,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	EgressPolicy string            `json:"egress_policy,omitempty"`
	Egress       map[string]any    `json:"egress,omitempty"`
}

// BrowserEgressOptions configures outbound network routing for a Cloud Browser.
type BrowserEgressOptions struct {
	Mode           string   `json:"mode,omitempty"`
	Sticky         *bool    `json:"sticky,omitempty"`
	ProxySecretRef string   `json:"proxy_secret_ref,omitempty"`
	Allowlist      []string `json:"allowlist,omitempty"`
}

// CreateBrowserOptions configures a new Cloud Browser session.
type CreateBrowserOptions struct {
	VCPU           int
	MemoryMB       int
	TTLSeconds     *int
	ProfileID      string
	Region         string
	Metadata       map[string]string
	Egress         *BrowserEgressOptions
	Project        string
	IdempotencyKey string
}

// ListBrowsersOptions filters and paginates Cloud Browser listings.
type ListBrowsersOptions struct {
	Status  string
	Project string
	Limit   int
	Cursor  string
}

// BrowserPage holds one page of Cloud Browser listings.
type BrowserPage struct {
	Browsers   []BrowserInfo `json:"browsers"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// ForkBrowserOptions configures POST /v1/browsers/{id}/fork.
type ForkBrowserOptions struct {
	Count          int
	TTLSeconds     *int
	Metadata       map[string]string
	IdempotencyKey string
}

// BrowserLiveViewStream configures Live View streaming parameters.
type BrowserLiveViewStream struct {
	Mode    string `json:"mode,omitempty"`
	Quality int    `json:"quality,omitempty"`
	MaxFPS  int    `json:"max_fps,omitempty"`
	Format  string `json:"format,omitempty"`
}

// BrowserLiveViewOptions configures POST /v1/browsers/{id}/live-view.
type BrowserLiveViewOptions struct {
	Mode           string
	TTLSeconds     *int
	FrameAncestors []string
	Subject        string
	Stream         *BrowserLiveViewStream
}

// BrowserLiveViewStreamInfo describes the negotiated Live View stream settings.
type BrowserLiveViewStreamInfo struct {
	Mode     string `json:"mode"`
	Quality  int    `json:"quality"`
	MaxFPS   int    `json:"max_fps"`
	Format   string `json:"format"`
	Adaptive bool   `json:"adaptive"`
}

// BrowserLiveView is a signed Live View link returned by POST /v1/browsers/{id}/live-view.
type BrowserLiveView struct {
	BrowserID        string                    `json:"browser_id"`
	Mode             string                    `json:"mode"`
	CanControl       bool                      `json:"can_control"`
	Token            string                    `json:"token"`
	JTI              string                    `json:"jti"`
	ExpiresAt        string                    `json:"expires_at"`
	ExpiresInSeconds int                       `json:"expires_in_seconds"`
	LiveViewURL      string                    `json:"live_view_url"`
	FrameAncestors   []string                  `json:"frame_ancestors"`
	Stream           BrowserLiveViewStreamInfo `json:"stream"`
}

// BrowserAccessibilityBounds is the bounding box of an accessibility tree node.
type BrowserAccessibilityBounds struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// BrowserAccessibilityRef is one element in a browser accessibility tree snapshot.
type BrowserAccessibilityRef struct {
	Ref      string                      `json:"ref"`
	Role     string                      `json:"role"`
	Name     string                      `json:"name"`
	Value    string                      `json:"value,omitempty"`
	Focused  bool                        `json:"focused,omitempty"`
	Disabled bool                        `json:"disabled,omitempty"`
	Bounds   *BrowserAccessibilityBounds `json:"bounds,omitempty"`
}

// BrowserAccessibilityTree is returned by GET /v1/browsers/{id}/computer/axtree.
type BrowserAccessibilityTree struct {
	BrowserID string                    `json:"browser_id"`
	RefCount  int                       `json:"ref_count"`
	Refs      []BrowserAccessibilityRef `json:"refs"`
}

// BrowserAxTreeOptions configures GET /v1/browsers/{id}/computer/axtree.
type BrowserAxTreeOptions struct {
	MaxRefs int
}

// Browser is a handle to a Cloud Browser session.
type Browser struct {
	BrowserInfo
	client *Client
}

func validateBrowserID(id string) (string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return "", errors.New("a non-empty browser ID is required")
	}
	return url.PathEscape(id), nil
}

func browserCreateBody(options CreateBrowserOptions) map[string]any {
	body := make(map[string]any)
	if options.VCPU != 0 {
		body["vcpu"] = options.VCPU
	}
	if options.MemoryMB != 0 {
		body["memory_mb"] = options.MemoryMB
	}
	if options.TTLSeconds != nil {
		body["ttl_seconds"] = *options.TTLSeconds
	}
	if options.ProfileID != "" {
		body["profile_id"] = options.ProfileID
	}
	if options.Region != "" {
		body["region"] = options.Region
	}
	if options.Metadata != nil {
		body["metadata"] = options.Metadata
	}
	if options.Project != "" {
		body["project"] = options.Project
	}
	if options.Egress != nil {
		egress := make(map[string]any)
		if options.Egress.Mode != "" {
			egress["mode"] = options.Egress.Mode
		}
		if options.Egress.Sticky != nil {
			egress["sticky"] = *options.Egress.Sticky
		}
		if options.Egress.ProxySecretRef != "" {
			egress["proxy_secret_ref"] = options.Egress.ProxySecretRef
		}
		if options.Egress.Allowlist != nil {
			egress["allowlist"] = options.Egress.Allowlist
		}
		body["egress"] = egress
	}
	return body
}

// CreateBrowser creates a new Cloud Browser session via POST /v1/browsers.
func (c *Client) CreateBrowser(ctx context.Context, options CreateBrowserOptions) (*Browser, error) {
	var info BrowserInfo
	if err := c.transport.requestInto(ctx, http.MethodPost, "/v1/browsers", browserCreateBody(options), options.IdempotencyKey, &info); err != nil {
		return nil, err
	}
	return &Browser{BrowserInfo: info, client: c}, nil
}

// GetBrowser fetches an existing Cloud Browser session via GET /v1/browsers/{id}.
func (c *Client) GetBrowser(ctx context.Context, id string) (*Browser, error) {
	segment, err := validateBrowserID(id)
	if err != nil {
		return nil, err
	}
	var info BrowserInfo
	if err := c.transport.requestInto(ctx, http.MethodGet, "/v1/browsers/"+segment, nil, "", &info); err != nil {
		return nil, err
	}
	return &Browser{BrowserInfo: info, client: c}, nil
}

// ListBrowsersPage fetches a single page of Cloud Browser sessions via GET /v1/browsers.
func (c *Client) ListBrowsersPage(ctx context.Context, options ListBrowsersOptions) (*BrowserPage, error) {
	query := url.Values{}
	if options.Status != "" {
		query.Set("status", options.Status)
	}
	if options.Project != "" {
		query.Set("project", options.Project)
	}
	if options.Limit != 0 {
		query.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.Cursor != "" {
		query.Set("cursor", options.Cursor)
	}
	path := "/v1/browsers"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var page BrowserPage
	if err := c.transport.requestInto(ctx, http.MethodGet, path, nil, "", &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// ListBrowsers lists all matching Cloud Browser sessions, automatically paginating.
func (c *Client) ListBrowsers(ctx context.Context, options ListBrowsersOptions) ([]BrowserInfo, error) {
	var all []BrowserInfo
	opts := options
	for {
		page, err := c.ListBrowsersPage(ctx, opts)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Browsers...)
		if page.NextCursor == "" {
			return all, nil
		}
		opts.Cursor = page.NextCursor
	}
}

// DeleteBrowser deletes a Cloud Browser session via DELETE /v1/browsers/{id}.
// Destroy is idempotent and treats 404 as already released.
func (c *Client) DeleteBrowser(ctx context.Context, id string) error {
	segment, err := validateBrowserID(id)
	if err != nil {
		return err
	}
	return c.transport.destroy(ctx, "/v1/browsers/"+segment)
}

// PauseBrowser pauses a live Cloud Browser session via POST /v1/browsers/{id}/pause.
func (c *Client) PauseBrowser(ctx context.Context, id string) (*BrowserInfo, error) {
	segment, err := validateBrowserID(id)
	if err != nil {
		return nil, err
	}
	var info BrowserInfo
	if err := c.transport.requestInto(ctx, http.MethodPost, "/v1/browsers/"+segment+"/pause", map[string]any{}, "", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ResumeBrowser resumes a paused Cloud Browser session via POST /v1/browsers/{id}/resume.
func (c *Client) ResumeBrowser(ctx context.Context, id string) (*BrowserInfo, error) {
	segment, err := validateBrowserID(id)
	if err != nil {
		return nil, err
	}
	var info BrowserInfo
	if err := c.transport.requestInto(ctx, http.MethodPost, "/v1/browsers/"+segment+"/resume", map[string]any{}, "", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ForkBrowser clones a live Cloud Browser session via POST /v1/browsers/{id}/fork.
func (c *Client) ForkBrowser(ctx context.Context, id string, options ForkBrowserOptions) ([]*Browser, error) {
	segment, err := validateBrowserID(id)
	if err != nil {
		return nil, err
	}
	count := options.Count
	if count <= 0 {
		count = 1
	}
	body := map[string]any{"count": count}
	if options.TTLSeconds != nil {
		body["ttl_seconds"] = *options.TTLSeconds
	}
	if options.Metadata != nil {
		body["metadata"] = options.Metadata
	}
	var wire struct {
		Children []BrowserInfo `json:"children"`
	}
	if err := c.transport.requestInto(ctx, http.MethodPost, "/v1/browsers/"+segment+"/fork", body, options.IdempotencyKey, &wire); err != nil {
		return nil, err
	}
	children := make([]*Browser, 0, len(wire.Children))
	for _, info := range wire.Children {
		children = append(children, &Browser{BrowserInfo: info, client: c})
	}
	return children, nil
}

// BrowserLiveView mints a signed Live View link via POST /v1/browsers/{id}/live-view.
func (c *Client) BrowserLiveView(ctx context.Context, id string, options BrowserLiveViewOptions) (*BrowserLiveView, error) {
	segment, err := validateBrowserID(id)
	if err != nil {
		return nil, err
	}
	mode := options.Mode
	if mode == "" {
		mode = "view"
	}
	body := map[string]any{"mode": mode}
	if options.TTLSeconds != nil {
		body["ttl_seconds"] = *options.TTLSeconds
	}
	if options.FrameAncestors != nil {
		body["frame_ancestors"] = options.FrameAncestors
	}
	if options.Subject != "" {
		body["subject"] = options.Subject
	}
	if options.Stream != nil {
		stream := make(map[string]any)
		if options.Stream.Mode != "" {
			stream["mode"] = options.Stream.Mode
		}
		if options.Stream.Quality != 0 {
			stream["quality"] = options.Stream.Quality
		}
		if options.Stream.MaxFPS != 0 {
			stream["max_fps"] = options.Stream.MaxFPS
		}
		if options.Stream.Format != "" {
			stream["format"] = options.Stream.Format
		}
		body["stream"] = stream
	}
	var result BrowserLiveView
	if err := c.transport.requestInto(ctx, http.MethodPost, "/v1/browsers/"+segment+"/live-view", body, "", &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// BrowserComputerAction executes a Computer Use action via POST /v1/browsers/{id}/computer/action.
func (c *Client) BrowserComputerAction(ctx context.Context, id string, action map[string]any) (map[string]any, error) {
	segment, err := validateBrowserID(id)
	if err != nil {
		return nil, err
	}
	if action == nil {
		return nil, errors.New("computer action payload must not be nil")
	}
	var result map[string]any
	if err := c.transport.requestInto(ctx, http.MethodPost, "/v1/browsers/"+segment+"/computer/action", action, "", &result); err != nil {
		return nil, err
	}
	return result, nil
}

// BrowserAxTree fetches the browser's accessibility tree via GET /v1/browsers/{id}/computer/axtree.
func (c *Client) BrowserAxTree(ctx context.Context, id string, options BrowserAxTreeOptions) (*BrowserAccessibilityTree, error) {
	segment, err := validateBrowserID(id)
	if err != nil {
		return nil, err
	}
	path := "/v1/browsers/" + segment + "/computer/axtree"
	if options.MaxRefs > 0 {
		path += "?max_refs=" + strconv.Itoa(options.MaxRefs)
	}
	var result BrowserAccessibilityTree
	if err := c.transport.requestInto(ctx, http.MethodGet, path, nil, "", &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// StableCDPURL returns the lasting CDP endpoint for this browser session
// (intended to be paired with CDPHeaders).
func (b *Browser) StableCDPURL() string {
	return b.client.Endpoint() + "/v1/browsers/" + url.PathEscape(b.ID) + "/cdp"
}

// CDPWSURL returns the WebSocket CDP address for this browser session.
func (b *Browser) CDPWSURL() string {
	u := b.StableCDPURL()
	switch {
	case strings.HasPrefix(u, "https://"):
		return "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		return "ws://" + strings.TrimPrefix(u, "http://")
	default:
		return u
	}
}

// CDPHeaders returns the Authorization header needed to connect to StableCDPURL / CDPWSURL.
func (b *Browser) CDPHeaders() http.Header {
	headers := http.Header{}
	if b.client.transport.token != "" {
		headers.Set("Authorization", "Bearer "+b.client.transport.token)
	}
	return headers
}

// Refresh reloads this browser session's metadata from GET /v1/browsers/{id}.
func (b *Browser) Refresh(ctx context.Context) (*BrowserInfo, error) {
	updated, err := b.client.GetBrowser(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	b.BrowserInfo = updated.BrowserInfo
	return &b.BrowserInfo, nil
}

// Delete releases this browser session.
func (b *Browser) Delete(ctx context.Context) error {
	if err := b.client.DeleteBrowser(ctx, b.ID); err != nil {
		return err
	}
	b.Status = "released"
	return nil
}

// Pause pauses this browser session.
func (b *Browser) Pause(ctx context.Context) error {
	info, err := b.client.PauseBrowser(ctx, b.ID)
	if err != nil {
		return err
	}
	if info.Status != "" {
		b.Status = info.Status
	}
	return nil
}

// Resume resumes this browser session.
func (b *Browser) Resume(ctx context.Context) error {
	info, err := b.client.ResumeBrowser(ctx, b.ID)
	if err != nil {
		return err
	}
	if info.Status != "" {
		b.Status = info.Status
	}
	if info.CDPURL != "" {
		b.CDPURL = info.CDPURL
	}
	if info.LiveViewURL != "" {
		b.LiveViewURL = info.LiveViewURL
	}
	return nil
}

// Fork clones this browser session.
func (b *Browser) Fork(ctx context.Context, options ForkBrowserOptions) ([]*Browser, error) {
	return b.client.ForkBrowser(ctx, b.ID, options)
}

// LiveView mints a signed Live View link for this browser session.
func (b *Browser) LiveView(ctx context.Context, options BrowserLiveViewOptions) (*BrowserLiveView, error) {
	return b.client.BrowserLiveView(ctx, b.ID, options)
}

// ComputerAction executes a Computer Use action on this browser session.
func (b *Browser) ComputerAction(ctx context.Context, action map[string]any) (map[string]any, error) {
	return b.client.BrowserComputerAction(ctx, b.ID, action)
}

// AxTree fetches this browser session's accessibility tree.
func (b *Browser) AxTree(ctx context.Context, options BrowserAxTreeOptions) (*BrowserAccessibilityTree, error) {
	return b.client.BrowserAxTree(ctx, b.ID, options)
}
