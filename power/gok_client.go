package power

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const gokRequestTimeout = 5 * time.Second

// gokClient reads the site's battery, PV and grid meter from gok-cs
// (GET /api/site-power, P-149).
type gokClient struct {
	baseUrl string
	token   string
	agentId string
	battery string
	http    *http.Client
}

func newGokClient(baseUrl, token, agentId, battery string) *gokClient {
	return &gokClient{
		baseUrl: strings.TrimRight(baseUrl, "/"),
		token:   token,
		agentId: agentId,
		battery: battery,
		http:    &http.Client{Timeout: gokRequestTimeout},
	}
}

func (c *gokClient) fetch(ctx context.Context) (*SiteReading, error) {
	q := url.Values{}
	q.Set("agent_id", c.agentId)
	if c.battery != "" {
		q.Set("battery", c.battery)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseUrl+"/api/site-power?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Token "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gok-cs status %d", resp.StatusCode)
	}
	var r SiteReading
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("gok-cs answer unreadable: %w", err)
	}
	if r.MeasuredAt.IsZero() {
		return nil, fmt.Errorf("gok-cs answer without measured_at")
	}
	return &r, nil
}
