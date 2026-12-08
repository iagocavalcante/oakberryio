// Package cfdns is a minimal Cloudflare DNS client on the standard library.
// oakd uses it to create, take over and remove the proxied CNAME records that
// point an app's custom domain at this box's tunnel. It deliberately covers
// only that: CNAME records, one provider, no caching.
package cfdns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ManagedComment marks records oak created. Removal only ever deletes records
// carrying it, so a record someone made by hand is never destroyed by oak.
const ManagedComment = "managed-by: oakberryio"

const defaultBaseURL = "https://api.cloudflare.com/client/v4"

// maxResponseBytes bounds how much of a response is read, so a misbehaving
// endpoint cannot exhaust memory.
const maxResponseBytes = 4 << 20

// ErrNoZone means no zone in the account covers the hostname.
var ErrNoZone = errors.New("cfdns: no zone in this account covers the hostname")

// Zone is a Cloudflare zone (a registered domain in the account).
type Zone struct{ ID, Name string }

// Record is a DNS record as Cloudflare returns it.
type Record struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment"`
}

// Managed reports whether oak created the record.
func (r Record) Managed() bool { return r.Comment == ManagedComment }

// Client talks to the Cloudflare v4 API with a bearer token. The token is
// only ever placed in the Authorization header; it never appears in errors.
type Client struct {
	BaseURL string       // "" means the Cloudflare default
	Token   string       // API token with Zone:Read and DNS:Edit
	HTTP    *http.Client // nil means a client with a 10s timeout
}

var defaultHTTP = &http.Client{Timeout: 10 * time.Second}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Success bool            `json:"success"`
	Errors  []apiError      `json:"errors"`
	Result  json.RawMessage `json:"result"`
}

// recordBody is the full record oak writes; PUT overwrites, so the type is
// always included.
type recordBody struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl"`
	Comment string `json:"comment"`
}

func cnameBody(host, target string) recordBody {
	// ttl 1 is Cloudflare's "automatic", the only value valid for proxied records.
	return recordBody{Type: "CNAME", Name: host, Content: target, Proxied: true, TTL: 1, Comment: ManagedComment}
}

// do performs one request and decodes the result into out (when non-nil).
// Non-2xx statuses and success:false both become errors carrying Cloudflare's
// messages.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	base := c.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("cloudflare %s %s: read response: %w", method, path, err)
	}

	var env envelope
	decodeErr := json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode > 299 || decodeErr != nil || !env.Success {
		return fmt.Errorf("cloudflare %s %s: %s", method, path, failureDetail(resp.StatusCode, env, decodeErr))
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("cloudflare %s %s: decode result: %w", method, path, err)
		}
	}
	return nil
}

func failureDetail(status int, env envelope, decodeErr error) string {
	var msgs []string
	for _, e := range env.Errors {
		msgs = append(msgs, fmt.Sprintf("%s (code %d)", e.Message, e.Code))
	}
	switch {
	case len(msgs) > 0:
		return fmt.Sprintf("HTTP %d: %s", status, strings.Join(msgs, "; "))
	case decodeErr != nil:
		return fmt.Sprintf("HTTP %d: unreadable response", status)
	default:
		return fmt.Sprintf("HTTP %d", status)
	}
}

// FindZone returns the zone covering host: the hostname itself or its
// nearest parent that is a zone in the account (www.misesnag.app finds
// misesnag.app). Parents stop before a bare TLD. ErrNoZone if none match.
func (c *Client) FindZone(ctx context.Context, host string) (Zone, error) {
	labels := strings.Split(strings.TrimSuffix(strings.ToLower(host), "."), ".")
	for i := 0; len(labels)-i >= 2; i++ {
		name := strings.Join(labels[i:], ".")
		var zones []Zone
		var raw []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := c.do(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(name), nil, &raw); err != nil {
			return Zone{}, err
		}
		for _, z := range raw {
			zones = append(zones, Zone{ID: z.ID, Name: z.Name})
		}
		if len(zones) > 0 {
			return zones[0], nil
		}
	}
	return Zone{}, fmt.Errorf("%w: %s", ErrNoZone, host)
}

// GetRecord returns the first CNAME, A or AAAA record for the exact name, or
// nil, nil when there is none. Other types (TXT, MX, ...) do not serve
// traffic for the name and are ignored.
func (c *Client) GetRecord(ctx context.Context, zoneID, host string) (*Record, error) {
	var recs []Record
	path := "/zones/" + url.PathEscape(zoneID) + "/dns_records?name=" + url.QueryEscape(host)
	if err := c.do(ctx, http.MethodGet, path, nil, &recs); err != nil {
		return nil, err
	}
	for i := range recs {
		switch recs[i].Type {
		case "CNAME", "A", "AAAA":
			return &recs[i], nil
		}
	}
	return nil, nil
}

// CreateCNAME creates a proxied CNAME host -> target carrying ManagedComment.
func (c *Client) CreateCNAME(ctx context.Context, zoneID, host, target string) (Record, error) {
	var rec Record
	path := "/zones/" + url.PathEscape(zoneID) + "/dns_records"
	if err := c.do(ctx, http.MethodPost, path, cnameBody(host, target), &rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// ReplaceRecord overwrites an existing record with a managed proxied CNAME
// (type included, so an A record becomes a CNAME). Callers must have been
// explicitly told to take the record over.
func (c *Client) ReplaceRecord(ctx context.Context, zoneID, recordID, host, target string) (Record, error) {
	var rec Record
	path := "/zones/" + url.PathEscape(zoneID) + "/dns_records/" + url.PathEscape(recordID)
	if err := c.do(ctx, http.MethodPut, path, cnameBody(host, target), &rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// DeleteRecord removes a record. The caller decides whether that is safe;
// oakd only deletes records that are Managed and point at its tunnel.
func (c *Client) DeleteRecord(ctx context.Context, zoneID, recordID string) error {
	path := "/zones/" + url.PathEscape(zoneID) + "/dns_records/" + url.PathEscape(recordID)
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}
