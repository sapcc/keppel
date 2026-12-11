// SPDX-FileCopyrightText: 2020 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/opencontainers/go-digest"
)

// UploadMonolithicBlob performs a monolithic blob upload. On success, the
// blob's digest is returned.
func (c *RepoClient) UploadMonolithicBlob(ctx context.Context, contents []byte) (digest.Digest, error) {
	d := digest.Canonical.FromBytes(contents)

	resp, err := c.doRequest(ctx, repoRequest{
		Method:    "POST",
		PathOrURL: "blobs/uploads/",
		Query:     url.Values{"digest": []string{d.String()}},
		Headers: http.Header{
			"Content-Length": {strconv.FormatUint(uint64(len(contents)), 10)},
			"Content-Type":   {"application/octet-stream"},
		},
		Body:         bytes.NewReader(contents),
		ExpectStatus: http.StatusCreated,
	})
	if err == nil {
		resp.Body.Close()
	}
	return d, err
}

// UploadManifest uploads a manifest. If `tagName` is not empty, this tag name
// is used, otherwise the manifest is uploaded to its canonical digest. On
// success, the manifest's digest is returned.
func (c *RepoClient) UploadManifest(ctx context.Context, contents []byte, mediaType, tagName string) (digest.Digest, error) {
	d := digest.Canonical.FromBytes(contents)
	ref := tagName
	if tagName == "" {
		ref = d.String()
	}

	resp, err := c.doRequest(ctx, repoRequest{
		Method:    "PUT",
		PathOrURL: "manifests/" + url.PathEscape(ref),
		Headers: http.Header{
			"Content-Length": {strconv.Itoa(len(contents))},
			"Content-Type":   {mediaType},
		},
		Body:         bytes.NewReader(contents),
		ExpectStatus: http.StatusCreated,
	})
	if err == nil {
		resp.Body.Close()
	}
	return d, err
}
