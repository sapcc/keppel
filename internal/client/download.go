// SPDX-FileCopyrightText: 2020 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/opencontainers/go-digest"
	imagespecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sapcc/go-bits/errext"

	"github.com/sapcc/keppel/internal/keppel"
	"github.com/sapcc/keppel/internal/models"
)

// DownloadBlob fetches a blob's contents from this repository. If an error is
// returned, it's usually a *keppel.RegistryV2Error.
func (c *RepoClient) DownloadBlob(ctx context.Context, blobDigest digest.Digest) (contents io.ReadCloser, sizeBytes uint64, returnErr error) {
	resp, err := c.doRequest(ctx, repoRequest{
		Method:       "GET",
		PathOrURL:    "blobs/" + blobDigest.String(),
		ExpectStatus: http.StatusOK,
	})
	if err != nil {
		return nil, 0, err
	}
	sizeBytes, err = strconv.ParseUint(resp.Header.Get("Content-Length"), 10, 64)
	if err != nil {
		resp.Body.Close()
		return nil, 0, err
	}
	return resp.Body, sizeBytes, nil
}

// DownloadReferrers lists manifests whose Subject points to the given digest.
// Registries without the referrers API are treated as having no referrers.
func (c *RepoClient) DownloadReferrers(ctx context.Context, subjectDigest digest.Digest) ([]imagespecs.Descriptor, error) {
	req := repoRequest{
		Method:       http.MethodGet,
		PathOrURL:    "referrers/" + subjectDigest.String(),
		Headers:      http.Header{"Accept": {imagespecs.MediaTypeImageIndex}},
		ExpectStatus: http.StatusOK,
	}
	resp, err := c.doRequest(ctx, req)
	if err != nil {
		var status int
		if rerr, ok := errext.As[*keppel.RegistryV2Error](err); ok {
			status = rerr.Status
		} else if serr, ok := errext.As[unexpectedStatusCodeError](err); ok {
			status = serr.actualStatusCode
		}
		if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
			return nil, nil
		}
		return nil, err
	}
	visited := map[string]struct{}{resp.Request.URL.String(): {}}
	var referrers []imagespecs.Descriptor
	for {
		var index imagespecs.Index
		err := json.NewDecoder(resp.Body).Decode(&index)
		closeErr := resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		referrers = append(referrers, index.Manifests...)
		nextURL, err := nextReferrersPage(resp)
		if err != nil {
			return nil, err
		}
		if nextURL == nil {
			return referrers, nil
		}
		req.PathOrURL = nextURL.String()
		if _, exists := visited[req.PathOrURL]; exists {
			return nil, fmt.Errorf("referrers pagination cycle at %s", req.PathOrURL)
		}
		visited[req.PathOrURL] = struct{}{}
		resp, err = c.doRequest(ctx, req)
		if err != nil {
			return nil, err
		}
	}
}

// Match Link entries without splitting commas inside URLs or quoted parameters.
var referrersLinkRx = regexp.MustCompile(`(?:^|,)\s*<([^>]*)>((?:[^",]|"(?:[^"\\]|\\.)*")*)`)

// Scan well-formed Link parameters, allowing unrelated valueless extensions.
var referrersLinkParamRx = regexp.MustCompile(`;\s*([^;=\s]+)(?:\s*=\s*("(?:[^"\\]|\\.)*"|[^;\s]+))?`)

func nextReferrersPage(resp *http.Response) (*url.URL, error) {
	for _, header := range resp.Header.Values("Link") {
		for _, link := range referrersLinkRx.FindAllStringSubmatch(header, -1) {
			for _, param := range referrersLinkParamRx.FindAllStringSubmatch(link[2], -1) {
				relations := strings.Fields(strings.ToLower(strings.Trim(param[2], `"`)))
				if strings.ToLower(param[1]) != "rel" || !slices.Contains(relations, "next") {
					continue
				}
				nextURL, err := url.Parse(link[1])
				if err != nil {
					return nil, fmt.Errorf("invalid referrers pagination URL: %w", err)
				}
				return resp.Request.URL.ResolveReference(nextURL), nil
			}
		}
	}
	return nil, nil
}

// DownloadManifestOpts appears in func DownloadManifest.
type DownloadManifestOpts struct {
	DoNotCountTowardsLastPulled bool
	ExtraHeaders                http.Header
}

// DownloadManifest fetches a manifest from this repository. If an error is
// returned, it's usually a *keppel.RegistryV2Error.
func (c *RepoClient) DownloadManifest(ctx context.Context, reference models.ManifestReference, opts *DownloadManifestOpts) (contents []byte, mediaType string, returnErr error) {
	if opts == nil {
		opts = &DownloadManifestOpts{}
	}

	hdr := make(http.Header)
	hdr.Set("Accept", strings.Join(keppel.ManifestMediaTypes, ", "))
	if opts.DoNotCountTowardsLastPulled {
		hdr.Set("X-Keppel-No-Count-Towards-Last-Pulled", "1")
	}
	for k, v := range opts.ExtraHeaders {
		if len(v) > 0 {
			hdr[k] = v
		}
	}

	resp, err := c.doRequest(ctx, repoRequest{
		Method:       "GET",
		PathOrURL:    "manifests/" + url.PathEscape(reference.String()),
		Headers:      hdr,
		ExpectStatus: http.StatusOK,
	})
	if err != nil {
		return nil, "", err
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err == nil {
		err = resp.Body.Close()
	} else {
		resp.Body.Close()
	}
	if err != nil {
		return nil, "", err
	}

	return respBytes, resp.Header.Get("Content-Type"), nil
}
