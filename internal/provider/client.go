package provider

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

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// Error represents a error from the bitbucket api.
type Error struct {
	// Message is the top-level error message returned by the mapbox api.
	Message  string `json:"message,omitempty"`
	APIError struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
	Type       string `json:"type,omitempty"`
	StatusCode int
	Method     string
	Endpoint   string
}

func (e Error) Error() string {
	message := e.Message
	if message == "" {
		message = e.APIError.Message
	}
	if message == "" {
		message = http.StatusText(e.StatusCode)
	}

	return fmt.Sprintf("API Error: %d %s %s: %s", e.StatusCode, e.Method, e.Endpoint, message)
}

const (
	// MapBoxEndpoint is the fqdn used to talk to bitbucket
	MapBoxEndpoint string = "https://api.mapbox.com/"
)

// Client is the base internal Client to talk to bitbuckets API. This should be a username and password
// the password should be a app-password.
type Client struct {
	AccessToken *string
	HTTPClient  *http.Client
	// BaseURL overrides MapBoxEndpoint, used in tests.
	BaseURL string
}

var errNoResponse = errors.New("no response returned from API")

// Do Will just call the bitbucket api but also add auth to it and some extra headers
func (c *Client) Do(ctx context.Context, method, endpoint string, payload *bytes.Buffer, contentType string) (*http.Response, error) {
	baseURL := MapBoxEndpoint
	if c.BaseURL != "" {
		baseURL = c.BaseURL
	}
	absoluteendpoint := baseURL + endpoint

	client := c.httpClient()
	req, err := c.buildRequest(ctx, method, absoluteendpoint, payload, contentType)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", c.redactURLError(err))
	}

	if resp == nil {
		return nil, fmt.Errorf("%w for %s %s", errNoResponse, method, absoluteendpoint)
	}

	if err := c.checkAPIError(resp, method, endpoint); err != nil {
		return resp, err
	}

	return resp, nil
}

// redactURLError strips the access token from the URL embedded in *url.Error so
// it does not leak into diagnostics or logs.
func (c *Client) redactURLError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || c.AccessToken == nil || *c.AccessToken == "" {
		return err
	}

	redacted := *urlErr
	redacted.URL = strings.ReplaceAll(urlErr.URL, url.QueryEscape(*c.AccessToken), "REDACTED")
	redacted.URL = strings.ReplaceAll(redacted.URL, *c.AccessToken, "REDACTED")
	return &redacted
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}

	return &http.Client{Timeout: httpTimeout}
}

// httpTimeout bounds each API request so an unresponsive endpoint cannot hang
// a plan or apply indefinitely.
const httpTimeout = 2 * time.Minute

func (c *Client) buildRequest(ctx context.Context, method, absoluteendpoint string, payload *bytes.Buffer, contentType string) (*http.Request, error) {
	var bodyreader io.Reader
	if payload != nil {
		bodyreader = payload
	}

	req, err := http.NewRequestWithContext(ctx, method, absoluteendpoint, bodyreader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	if c.AccessToken != nil {
		q := req.URL.Query()
		q.Add("access_token", *c.AccessToken)
		req.URL.RawQuery = q.Encode()
	}

	if payload != nil && contentType != "" {
		req.Header.Add("Content-Type", contentType)
	}

	req.Close = true
	return req, nil
}

// maxErrorBody caps how much of an error response is read into a diagnostic,
// so an HTML error page from a proxy does not flood the output.
const maxErrorBody = 4 << 10

func (c *Client) checkAPIError(resp *http.Response, method, endpoint string) error {
	if resp.StatusCode < 400 && resp.StatusCode >= 200 {
		return nil
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	apiError := Error{
		StatusCode: resp.StatusCode,
		Method:     method,
		Endpoint:   endpoint,
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err != nil {
		return fmt.Errorf("read error response: %w", err)
	}

	err = json.Unmarshal(body, &apiError)
	if err != nil {
		apiError.APIError.Message = strings.TrimSpace(string(body))
	}

	return apiError
}

// Get is just a helper method to do but with a GET verb
func (c *Client) Get(ctx context.Context, endpoint string) (*http.Response, error) {
	return c.Do(ctx, "GET", endpoint, nil, "application/json")
}

// Post is just a helper method to do but with a POST verb
func (c *Client) Post(ctx context.Context, endpoint string, jsonpayload *bytes.Buffer) (*http.Response, error) {
	return c.Do(ctx, "POST", endpoint, jsonpayload, "application/json")
}

// Patch is just a helper method to do but with a PATCH verb
func (c *Client) Patch(ctx context.Context, endpoint string, jsonpayload *bytes.Buffer) (*http.Response, error) {
	return c.Do(ctx, "PATCH", endpoint, jsonpayload, "application/json")
}

// Delete is just a helper to Do but with a DELETE verb
func (c *Client) Delete(ctx context.Context, endpoint string) (*http.Response, error) {
	return c.Do(ctx, "DELETE", endpoint, nil, "application/json")
}

// clientFromProviderData returns the *Client the provider passes to resources
// from Configure. It returns nil without error when the provider has not been
// configured yet.
func clientFromProviderData(providerData any, kind string) (*Client, diag.Diagnostics) {
	var diags diag.Diagnostics
	if providerData == nil {
		return nil, diags
	}

	client, ok := providerData.(*Client)
	if !ok {
		diags.AddError(
			fmt.Sprintf("Unexpected %s Configure Type", kind),
			fmt.Sprintf("Expected *Client, got: %T. Please report this issue to the provider developers.", providerData),
		)
	}

	return client, diags
}
