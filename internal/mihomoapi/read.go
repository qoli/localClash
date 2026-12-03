package mihomoapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("Mihomo API returned HTTP %d", e.Code) }

// ReadJSON decodes a complete controller snapshot directly from its stream.
// Unlike bounded diagnostic Request output, a large /proxies response cannot
// silently become a partial candidate inventory.
func (c *Client) ReadJSON(ctx context.Context, path string, result any) error {
	if c == nil {
		return errors.New("mihomo api client is nil")
	}
	path, err := validateAPIPath(path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	parsed, err := url.Parse(path)
	if err != nil {
		return err
	}
	parsed.Scheme, parsed.Host = "http", c.Controller
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return err
	}
	if c.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.Secret)
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Transport: &http.Transport{}}
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &StatusError{Code: response.StatusCode}
	}
	decoder := json.NewDecoder(response.Body)
	if err := decoder.Decode(result); err != nil {
		return fmt.Errorf("decode Mihomo snapshot: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("Mihomo snapshot contains multiple JSON values")
		}
		return fmt.Errorf("decode complete Mihomo snapshot: %w", err)
	}
	return nil
}
