// SPDX-FileCopyrightText: 2020 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"

	"maps"

	"github.com/sapcc/keppel/internal/keppel"
)

// RepoClient contains methods for interacting with a repository on a registry server.
type RepoClient struct {
	Scheme   string // either "http" or "https"
	Host     string // either a plain hostname or a host:port like "example.org:443"
	RepoName string

	// credentials (only needed for non-public repos)
	UserName string
	Password string

	// auth state
	token string
}

type repoRequest struct {
	Method       string
	PathOrURL    string // repository-relative path or absolute URL
	Query        url.Values
	Headers      http.Header
	Body         io.ReadSeeker
	ExpectStatus int
}

// SetToken can be used in tests to inject a pre-computed token and bypass the
// username/password requirement.
func (c *RepoClient) SetToken(token string) {
	c.token = token
}

func (c *RepoClient) sendRequest(ctx context.Context, r repoRequest, uri string) (*http.Response, *http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, r.Method, uri, r.Body)
	if err != nil {
		return nil, nil, err
	}
	maps.Copy(req.Header, r.Headers)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, keppel.ErrUnavailable.With(err.Error())
	}

	return resp, req, nil
}

func (c *RepoClient) doRequest(ctx context.Context, r repoRequest) (*http.Response, error) {
	if c.Scheme == "" {
		c.Scheme = "https"
	}

	baseURL := (&url.URL{
		Scheme: c.Scheme,
		Host:   c.Host,
		Path:   "/v2/",
	}).JoinPath(c.RepoName + "/")
	uri, err := baseURL.Parse(r.PathOrURL)
	if err != nil {
		return nil, err
	}
	// Do not forward the registry's credentials to a different origin.
	// This literal comparison assumes well-formed links with consistent host casing
	// and port representation; equivalent origins are not normalized.
	if uri.Scheme != c.Scheme || uri.Host != c.Host || uri.User != nil {
		return nil, fmt.Errorf("request URL points outside upstream registry: %s", uri)
	}
	if r.Query != nil {
		uri.RawQuery = r.Query.Encode()
	}
	// send request
	resp, req, err := c.sendRequest(ctx, r, uri.String())
	if err != nil {
		return nil, fmt.Errorf("during %s %s: %w", r.Method, uri, err)
	}

	// if it's a 401, do the auth challenge...
	if resp.StatusCode == http.StatusUnauthorized {
		authChallenge, err := ParseAuthChallenge(resp.Header)
		if err != nil {
			return nil, fmt.Errorf("cannot parse auth challenge from 401 response to %s %s: %w", r.Method, uri, err)
		}
		c.token, err = authChallenge.GetToken(ctx, c.UserName, c.Password)
		if err != nil {
			return nil, fmt.Errorf("authentication failed during %s %s: %w", r.Method, uri, err)
		}

		// ...then resend the request with the token
		if r.Body != nil {
			_, err = r.Body.Seek(0, io.SeekStart)
			if err != nil {
				return nil, err
			}
		}
		resp, _, err = c.sendRequest(ctx, r, uri.String())
		if err != nil {
			return nil, fmt.Errorf("during %s %s: %w", r.Method, uri, err)
		}
	}

	if resp.StatusCode != r.ExpectStatus {
		defer resp.Body.Close()

		// on error, try to parse the upstream RegistryV2Error so that we can proxy it
		// through to the client correctly
		//
		//NOTE: We use HasPrefix here because the actual Content-Type is usually
		// "application/json; charset=utf-8".
		if r.Method != http.MethodHead && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			var respData struct {
				Errors []*keppel.RegistryV2Error `json:"errors"`
			}
			err := json.NewDecoder(resp.Body).Decode(&respData)
			if err == nil && len(respData.Errors) > 0 {
				return nil, respData.Errors[0].WithStatus(resp.StatusCode)
			}
		}

		return nil, unexpectedStatusCodeError{req, r.ExpectStatus, resp.Status, resp.StatusCode}
	}

	return resp, nil
}

////////////////////////////////////////////////////////////////////////////////

type unexpectedStatusCodeError struct {
	req                *http.Request
	expectedStatusCode int
	actualStatusText   string
	actualStatusCode   int
}

func (e unexpectedStatusCodeError) Error() string {
	return fmt.Sprintf("during %s %s: expected status %d, but got %s",
		e.req.Method, html.EscapeString(e.req.URL.String()), e.expectedStatusCode, e.actualStatusText,
	)
}
