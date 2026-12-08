// SPDX-FileCopyrightText: 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	imagespecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sapcc/go-bits/must"
	"go.xyrillian.de/gg/assert"
	"go.xyrillian.de/gg/pgruntime"

	"github.com/sapcc/keppel/internal/client"
	"github.com/sapcc/keppel/internal/models"
	"github.com/sapcc/keppel/internal/test"
)

func TestMain(m *testing.M) {
	pgruntime.WithTestDB(m, m.Run)
}

func TestRepoClientBasic(t *testing.T) {
	ctx := t.Context()
	test.WithRoundTripper(func(tt *test.RoundTripper) {
		s := test.NewSetup(t,
			test.WithAccount(models.Account{Name: "test1", AuthTenantID: "test1authtenant"}),
			test.WithQuotas,
		)
		const hostName = "registry.example.org"
		tt.Handlers[hostName] = s.Handler
		s.AD.ExpectedUserName = "alice"
		s.AD.ExpectedPassword = "swordfish"
		s.AD.GrantedPermissions = "pull:test1authtenant,push:test1authtenant"

		rc := &client.RepoClient{
			Scheme:   "http",
			Host:     "registry.example.org",
			RepoName: "test1/foo",
			UserName: s.AD.ExpectedUserName,
			Password: s.AD.ExpectedPassword,
		}

		// test uploading an image using RepoClient
		img := test.GenerateImage(
			test.GenerateExampleLayer(1),
		)

		digest := must.ReturnT(rc.UploadMonolithicBlob(ctx, img.Layers[0].Contents))(t)
		assert.Equal(t, digest, img.Layers[0].Digest)

		digest = must.ReturnT(rc.UploadMonolithicBlob(ctx, img.Config.Contents))(t)
		assert.Equal(t, digest, img.Config.Digest)

		digest = must.ReturnT(rc.UploadManifest(ctx, img.Manifest.Contents, img.Manifest.MediaType, "latest"))(t)
		assert.Equal(t, digest, img.Manifest.Digest)

		// test downloading the same image using RepoClient
		buf, mediaType, err := rc.DownloadManifest(ctx, models.ManifestReference{Tag: "latest"}, nil)
		must.SucceedT(t, err)
		assert.Equal(t, string(buf), string(img.Manifest.Contents))
		assert.Equal(t, mediaType, img.Manifest.MediaType)

		readCloser, sizeBytes, err := rc.DownloadBlob(ctx, img.Config.Digest)
		must.SucceedT(t, err)
		buf = must.ReturnT(io.ReadAll(readCloser))(t)
		must.SucceedT(t, readCloser.Close())
		assert.Equal(t, sizeBytes, uint64(len(img.Config.Contents)))
		assert.Equal(t, string(buf), string(img.Config.Contents))

		readCloser, sizeBytes, err = rc.DownloadBlob(ctx, img.Layers[0].Digest)
		must.SucceedT(t, err)
		buf = must.ReturnT(io.ReadAll(readCloser))(t)
		must.SucceedT(t, readCloser.Close())
		assert.Equal(t, sizeBytes, uint64(len(img.Layers[0].Contents)))
		assert.Equal(t, string(buf), string(img.Layers[0].Contents))
	})
}

func TestRepoClientReferrersPagination(t *testing.T) {
	for _, tc := range []struct {
		name string
		link string
	}{
		{"query-relative", `<?page=2>; rel="next"`},
		{"path-relative", `<$PATH?page=2>; rel=next`},
		{"absolute", `<$ORIGIN$PATH?page=2>; rel="next"`},
		{"multiple-links", `<?page=0>; rel="prev", <?page=2>; rel="next"`},
		{"escaped-quote", `<?page=2>; title="a \"quote, still title"; rel="next"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subject := godigest.FromString("subject")
			expected := []imagespecs.Descriptor{
				{Digest: godigest.FromString("first artifact")},
				{Digest: godigest.FromString("second artifact")},
			}
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, r.URL.Path, "/v2/test1/foo/referrers/"+subject.String())
				assert.Equal(t, r.Header.Get("Authorization"), "Bearer test-token")
				requests = append(requests, r.URL.RequestURI())
				page := 0
				if r.URL.Query().Get("page") == "2" {
					page = 1
				} else {
					w.Header().Set("Link", strings.NewReplacer("$PATH", r.URL.Path, "$ORIGIN", "http://"+r.Host).Replace(tc.link))
				}
				w.Header().Set("Content-Type", imagespecs.MediaTypeImageIndex)
				must.SucceedT(t, json.NewEncoder(w).Encode(imagespecs.Index{
					SchemaVersion: 2,
					MediaType:     imagespecs.MediaTypeImageIndex,
					Manifests:     expected[page : page+1],
				}))
			}))
			defer server.Close()
			serverURL := must.ReturnT(url.Parse(server.URL))(t)
			rc := &client.RepoClient{Scheme: serverURL.Scheme, Host: serverURL.Host, RepoName: "test1/foo"}
			rc.SetToken("test-token")

			actual := must.ReturnT(rc.DownloadReferrers(t.Context(), subject))(t)
			assert.Equal(t, actual, expected)
			assert.Equal(t, requests, []string{
				"/v2/test1/foo/referrers/" + subject.String(),
				"/v2/test1/foo/referrers/" + subject.String() + "?page=2",
			})
		})
	}
}

func TestRepoClientReferrersPaginationCycle(t *testing.T) {
	test.WithRoundTripper(func(tt *test.RoundTripper) {
		tt.Handlers["registry.example.org"] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tt.Handlers["registry.example.org"] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("pagination must not request the same page again")
				http.Error(w, "repeated page", http.StatusInternalServerError)
			})
			w.Header().Set("Link", "<"+r.URL.RequestURI()+">; rel=next")
			_, err := io.WriteString(w, `{"schemaVersion":2,"manifests":[]}`)
			must.SucceedT(t, err)
		})
		rc := &client.RepoClient{Scheme: "http", Host: "registry.example.org", RepoName: "test1/foo"}
		_, err := rc.DownloadReferrers(t.Context(), godigest.FromString("subject"))
		assert.ErrEqual(t, err, fmt.Sprintf("referrers pagination cycle at http://registry.example.org/v2/test1/foo/referrers/%s", godigest.FromString("subject")))
	})
}

func TestRepoClientReferrersPaginationCrossOrigin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://other.example.org/referrers?page=2>; rel="next"`)
		_, err := io.WriteString(w, `{"schemaVersion":2,"manifests":[]}`)
		must.SucceedT(t, err)
	}))
	defer server.Close()
	serverURL := must.ReturnT(url.Parse(server.URL))(t)
	rc := &client.RepoClient{Scheme: serverURL.Scheme, Host: serverURL.Host, RepoName: "test1/foo"}
	rc.SetToken("test-token")

	_, err := rc.DownloadReferrers(t.Context(), godigest.FromString("subject"))
	assert.ErrEqual(t, err, "request URL points outside upstream registry: https://other.example.org/referrers?page=2")
}

func TestRepoClientReferrersPaginationPageErrors(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					http.Error(w, "page failed", status)
					return
				}
				w.Header().Set("Link", `<?page=2>; rel="next"`)
				_, err := io.WriteString(w, `{"schemaVersion":2,"manifests":[]}`)
				must.SucceedT(t, err)
			}))
			defer server.Close()
			serverURL := must.ReturnT(url.Parse(server.URL))(t)
			rc := &client.RepoClient{Scheme: serverURL.Scheme, Host: serverURL.Host, RepoName: "test1/foo"}
			rc.SetToken("test-token")
			_, err := rc.DownloadReferrers(t.Context(), godigest.FromString("subject"))
			assert.ErrEqual(t, err, fmt.Sprintf("during GET %s/v2/test1/foo/referrers/%s?page=2: expected status 200, but got %d %s", server.URL, godigest.FromString("subject"), status, http.StatusText(status)))
		})
	}
}
