// SPDX-FileCopyrightText: 2019-2020 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package registryv2

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sapcc/go-bits/errext"
	"github.com/sapcc/go-bits/httpapi"
	"github.com/sapcc/go-bits/logg"
	accept "github.com/timewasted/go-accept-headers"
	"go.xyrillian.de/gg/gsql"
	"go.xyrillian.de/gg/oblast"
	"go.xyrillian.de/gg/pathrouter"

	"github.com/sapcc/keppel/internal/api"
	"github.com/sapcc/keppel/internal/auth"
	"github.com/sapcc/keppel/internal/keppel"
	"github.com/sapcc/keppel/internal/models"
	"github.com/sapcc/keppel/internal/processor"
)

// This implements the HEAD/GET /v2/<repo>/manifests/<reference> endpoint.
func (a *API) handleGetOrHeadManifest(w http.ResponseWriter, r *http.Request) {
	httpapi.IdentifyEndpoint(r, "/v2/:account/:repo/manifests/:reference")
	ctx := r.Context()

	account, repo, authz, challenge := a.checkAccountAccess(w, r, createRepoIfMissingAndReplica, a.handleGetOrHeadManifestAnycast)
	if account == nil {
		return
	}

	err := api.CheckRateLimit(r, w, a.rle, *account, authz, keppel.ManifestPullAction, 1)
	if respondWithError(w, r, err) {
		return
	}

	reference := models.ParseManifestReference(pathrouter.VariableValue(r, "reference"))
	dbManifest, err := a.findManifestInDB(ctx, *repo, reference)
	var manifestBytes []byte

	if !errors.Is(err, sql.ErrNoRows) {
		if respondWithError(w, r, err) {
			return
		}
	}

	if errors.Is(err, sql.ErrNoRows) {
		// if the manifest does not exist there, we may have the option of replicating from upstream
		tryReplication, rerr := mayReplicateManifest(*account, *authz, *challenge, *repo, reference, r)
		if rerr != nil {
			rerr.WriteAsRegistryV2ResponseTo(w, r)
			return
		}

		if tryReplication {
			tagPolicies, err := api.GetTagPolicies(ctx, a.db, *account)
			if respondWithError(w, r, err) {
				return
			}

			dbManifest, manifestBytes, err = a.processor().ReplicateManifestAndReferrers(ctx, *account, *repo, reference, tagPolicies, nil, nil, keppel.AuditContext{
				UserIdentity: authz.UserIdentity,
				Request:      r,
			})
			// If replication failed with 401, attach our own challenge so that
			// docker/containerd retry with credentials against us (not against upstream).
			if rerr, ok := errext.As[*keppel.RegistryV2Error](err); ok && rerr.Status == http.StatusUnauthorized {
				err = challenge.AddTo(rerr)
			}
			if respondWithError(w, r, err) {
				return
			}
		} else {
			keppel.ErrManifestUnknown.With("").WithDetail(reference.Tag).WriteAsRegistryV2ResponseTo(w, r)
			return
		}
	} else {
		// if manifest was found in our DB, fetch the contents from the DB (or fall
		// back to the storage if the DB entry is not there for some reason)
		manifestBytes, err = a.getManifestContentFromDB(ctx, repo.ID, dbManifest.Digest)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				logg.Info("could not read manifest %s@%s from DB (falling back to read from storage): %s",
					repo.FullName(), dbManifest.Digest, err.Error())
			}
			manifestBytes, err = a.sd.ReadManifest(ctx, *account, repo.Name, dbManifest.Digest)
			if respondWithError(w, r, err) {
				return
			}
		}
	}

	// verify Accept header, if any
	if r.Header.Get("Accept") != "" {
		// Most user agents provide a single Accept header with comma-separated
		// entries, but some user agents that exist in the wild provide each entry
		// as a separate Accept header. The accept library only takes a single
		// header, so if multiple headers are given, we join them explicitly.
		//
		// See also: <https://github.com/moby/moby/blob/5e9ecffb4fe966c19b606dc7ccee921de2e8ba31/plugin/fetch_linux.go#L82-L92>
		acceptHeader := strings.Join(r.Header["Accept"], ", ")
		acceptRules := accept.Parse(acceptHeader)

		// does the Accept header cover the manifest itself?
		negotiatedMediaType, err := acceptRules.Negotiate(
			dbManifest.MediaType,
			// go-containerregistry can take any type of manifest when it accepts
			// "application/json" (it also explicitly accepts
			// "application/vnd.docker.distribution.manifest.v2+json" with higher
			// priority, but that doesn't help when we have an image list manifest)
			"application/json",
		)
		if err != nil {
			// the Accept header was malformed
			keppel.ErrManifestUnknown.With(err.Error()).WithStatus(http.StatusBadRequest).WriteAsRegistryV2ResponseTo(w, r)
			return
		}

		if negotiatedMediaType == "" {
			// we cannot serve the manifest itself, but maybe we can redirect into one of the acceptable
			// alternates
			manifestParsed, err := keppel.ParseManifest(dbManifest.MediaType, manifestBytes)
			if err != nil {
				keppel.ErrManifestInvalid.With(err.Error()).WriteAsRegistryV2ResponseTo(w, r)
				return
			}
			for _, subManifestDesc := range manifestParsed.AcceptableAlternates(account.PlatformFilter) {
				if acceptRules.Accepts(subManifestDesc.MediaType) {
					url := fmt.Sprintf("/v2/%s/manifests/%s", getRepoNameForURLPath(*repo, authz), subManifestDesc.Digest.String())
					w.Header().Set("Docker-Content-Digest", subManifestDesc.Digest.String())
					w.Header().Set("Location", url)
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
			}

			// there is not even an acceptable alternate, so we need to bail out
			msg := fmt.Sprintf("manifest type %s is not covered by Accept: %s", dbManifest.MediaType, acceptHeader)
			logg.Debug(msg)
			keppel.ErrManifestUnknown.With(msg).WithStatus(http.StatusNotAcceptable).WriteAsRegistryV2ResponseTo(w, r)
			return
		}
	}

	timeToString := func(t time.Time) string {
		return strconv.FormatInt(t.Unix(), 10)
	}

	securityInfo, err := keppel.GetSecurityInfo(ctx, a.db, dbManifest.RepositoryID, dbManifest.Digest)
	withoutSecurityInfo := errors.Is(err, sql.ErrNoRows)
	if !withoutSecurityInfo {
		if respondWithError(w, r, err) {
			return
		}
	}

	// write response
	w.Header().Set("Content-Length", strconv.FormatUint(uint64(len(manifestBytes)), 10))
	w.Header().Set("Content-Type", dbManifest.MediaType)
	w.Header().Set("Docker-Content-Digest", dbManifest.Digest.String())
	if !withoutSecurityInfo {
		w.Header().Set("X-Keppel-Vulnerability-Status", string(securityInfo.VulnerabilityStatus))
	}
	if t, ok := dbManifest.MinLayerCreatedAt.Unpack(); ok {
		w.Header().Set("X-Keppel-Min-Layer-Created-At", timeToString(t))
	}
	if t, ok := dbManifest.MaxLayerCreatedAt.Unpack(); ok {
		w.Header().Set("X-Keppel-Max-Layer-Created-At", timeToString(t))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(manifestBytes)
	}

	// count the pull unless a special header is set or the pull is performed by Trivy as part of our security scanning
	if r.Method == http.MethodGet && r.Header.Get("X-Keppel-No-Count-Towards-Last-Pulled") != "1" && authz.UserIdentity.UserType() != keppel.TrivyUser {
		l := prometheus.Labels{"account": string(account.Name), "auth_tenant_id": account.AuthTenantID, "method": "registry-api"}
		api.ManifestsPulledCounter.With(l).Inc()

		// update manifests.last_pulled_at
		_, err := gsql.Exec(ctx, a.db,
			`UPDATE manifests SET last_pulled_at = $1 WHERE repo_id = $2 AND digest = $3`,
			a.timeNow(), dbManifest.RepositoryID, dbManifest.Digest,
		)

		if err == nil {
			if dbManifest.LastPulledAt.IsSomeAnd(func(t time.Time) bool { return t.Before(a.timeNow().Add(-7 * 24 * time.Hour)) }) {
				userNameDisplay := authz.UserIdentity.UserName()
				if authz.UserIdentity.UserType() == keppel.AnonymousUser {
					userNameDisplay = "<anonymous>"
				}
				logg.Info("last_pulled_at timestamp of manifest %s@%s got updated by more than 7 days by user %q, user agent %q",
					repo.FullName(), dbManifest.Digest, userNameDisplay, r.Header.Get("User-Agent"))
			}
		} else {
			logg.Error("could not update last_pulled_at timestamp on manifest %s@%s: %s", repo.FullName(), dbManifest.Digest, err.Error())
		}

		// also update tags.last_pulled_at if applicable
		if reference.IsTag() {
			_, err := gsql.Exec(ctx, a.db,
				`UPDATE tags SET last_pulled_at = $1 WHERE repo_id = $2 AND digest = $3 AND name = $4`,
				a.timeNow(), dbManifest.RepositoryID, dbManifest.Digest, reference.Tag,
			)
			if err != nil {
				logg.Error("could not update last_pulled_at timestamp on tag %s/%s: %s", repo.FullName(), reference.Tag, err.Error())
			}
		}
	}
}

// Checks whether the requesting user may replicate missing manifests in this account/repo.
// If not, returns either false (to render a regular 404 response) or an error (to render a custom response).
func mayReplicateManifest(account models.ReducedAccount, authz auth.Authorization, challenge auth.Challenge, repo models.ReducedRepository, reference models.ManifestReference, r *http.Request) (bool, *keppel.RegistryV2Error) {
	// check account eligibility
	if !account.IsReplica() {
		return false, nil // not a replica account of any kind
	}
	if account.IsDeleting {
		return false, nil // refuse to add new images to an account that is being deleted
	}

	// check user eligibility
	userType := authz.UserIdentity.UserType()
	if userType == keppel.TrivyUser {
		return false, nil // our internal Trivy instance may only check images that are already replicated
	}
	if userType == keppel.PeerUser {
		// other Keppels replicating from us usually see the true state of the manifest
		//
		// (esp. for the case where this account is an external replica, and the other Keppel holds a replica of it,
		// when a user deletes a replicated image here, we want this deletion to be replicated into the replica,
		// so we need to report 404 here; though usually replication between Keppel is handled by the specialized
		// manifest-sync API, this fallback path should also have the same effect)
		//
		// HOWEVER: authenticated users interacting with a replica in a different Keppel should be able to trigger
		// a replication in the external replica here (i.e. replication from external -> external replica -> replica
		// should be possible with a single request to the internal replica account), so we do allow replication
		// by a PeerUser if it is acting on behalf of a RegularUser with appropriate permissions
		if account.ExternalPeerURL != "" {
			requestingUserType := r.Header.Get("X-Keppel-Requesting-User-Type")
			if requestingUserType == keppel.RegularUser.String() {
				return true, nil
			}
			// if the peer is acting on behalf of an anonymous user, emit a 401 with a challenge so that the peer can forward it to the actual client
			if requestingUserType == keppel.AnonymousUser.String() {
				return false, anonymousReplicationDeniedError(challenge, repo, reference, r.Host)
			}
		}
		return false, nil
	}

	// when replicating from external, only authenticated users can trigger the replication
	if account.ExternalPeerURL != "" && userType != keppel.RegularUser {
		if !authz.ScopeSet.AllowsAnonymousFirstPullOn(repo.FullName()) {
			return false, anonymousReplicationDeniedError(challenge, repo, reference, r.Host)
		}
	}

	return true, nil
}

// anonymousReplicationDeniedError builds the 401 + challenge response used in replications to workaround quirks in Docker client.
func anonymousReplicationDeniedError(challenge auth.Challenge, repo models.ReducedRepository, reference models.ManifestReference, host string) *keppel.RegistryV2Error {
	rerr := keppel.ErrDenied.With(fmt.Sprintf("image %q does not exist here, and anonymous users may not replicate images",
		models.ImageReference{Host: host, RepoName: repo.FullName(), Reference: reference}))
	// this must be a 401 and include a challenge; clients should be able to understand that
	// they can retry this after authenticating and expect a different result
	return challenge.AddTo(rerr).WithStatus(http.StatusUnauthorized)
}

func (a *API) findManifestInDB(ctx context.Context, repo models.ReducedRepository, reference models.ManifestReference) (*models.Manifest, error) {
	// resolve tag into digest if necessary
	refDigest := reference.Digest
	if reference.IsTag() {
		digestStr, err := oblast.SelectOne[string](ctx, a.db,
			`SELECT digest FROM tags WHERE repo_id = $1 AND name = $2`,
			repo.ID, reference.Tag,
		)
		if err != nil {
			return nil, err
		}
		if digestStr == "" {
			return nil, sql.ErrNoRows
		}
		refDigest, err = digest.Parse(digestStr)
		if err != nil {
			return nil, err
		}
	}

	result, err := keppel.FindManifest(ctx, a.db, repo, refDigest)
	return &result, err
}

func (a *API) getManifestContentFromDB(ctx context.Context, repoID int64, digestStr digest.Digest) ([]byte, error) {
	return oblast.SelectOne[[]byte](ctx, a.db,
		`SELECT content FROM manifest_contents WHERE repo_id = $1 AND digest = $2`,
		repoID, digestStr,
	)
}

func (a *API) handleGetOrHeadManifestAnycast(w http.ResponseWriter, r *http.Request, info anycastRequestInfo) {
	err := a.cfg.ReverseProxyAnycastRequestToPeer(w, r, info.PrimaryHostName)
	if respondWithError(w, r, err) {
		return
	}
	api.ManifestsPulledCounter.With(info.asPrometheusLabels()).Inc()
}

// This implements the DELETE /v2/<repo>/manifests/<reference> endpoint.
func (a *API) handleDeleteManifest(w http.ResponseWriter, r *http.Request) {
	httpapi.IdentifyEndpoint(r, "/v2/:account/:repo/manifests/:reference")
	ctx := r.Context()

	account, repo, authz, _ := a.checkAccountAccess(w, r, failIfRepoMissing, nil)
	if account == nil {
		return
	}

	tagPolicies, err := api.GetTagPolicies(ctx, a.db, *account)
	if respondWithError(w, r, err) {
		return
	}

	// delete tag or manifest from the database
	ref := models.ParseManifestReference(pathrouter.VariableValue(r, "reference"))
	actx := keppel.AuditContext{
		UserIdentity: authz.UserIdentity,
		Request:      r,
	}
	if ref.IsTag() {
		err = a.processor().DeleteTag(ctx, *account, *repo, ref.Tag, tagPolicies, actx)
	} else {
		err = a.processor().DeleteManifest(ctx, *account, *repo, ref.Digest, tagPolicies, actx)
	}
	if errors.Is(err, sql.ErrNoRows) {
		keppel.ErrManifestUnknown.With("no such manifest").WriteAsRegistryV2ResponseTo(w, r)
		return
	}
	if respondWithError(w, r, err) {
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// This implements the PUT /v2/<repo>/manifests/<reference> endpoint.
func (a *API) handlePutManifest(w http.ResponseWriter, r *http.Request) {
	httpapi.IdentifyEndpoint(r, "/v2/:account/:repo/manifests/:reference")
	ctx := r.Context()

	account, repo, authz, _ := a.checkAccountAccess(w, r, createRepoIfMissing, nil)
	if account == nil {
		return
	}

	err := api.CheckRateLimit(r, w, a.rle, *account, authz, keppel.ManifestPushAction, 1)
	if respondWithError(w, r, err) {
		return
	}

	// forbid pushing into replica accounts
	if account.UpstreamPeerHostName != "" {
		msg := fmt.Sprintf("cannot push into replica account (push to %s/%s/%s instead!)",
			account.UpstreamPeerHostName, account.Name, repo.Name,
		)
		keppel.ErrUnsupported.With(msg).WithStatus(http.StatusMethodNotAllowed).WriteAsRegistryV2ResponseTo(w, r)
		return
	}
	if account.ExternalPeerURL != "" {
		msg := fmt.Sprintf("cannot push into external replica account (push to %s/%s instead!)",
			account.ExternalPeerURL, repo.Name,
		)
		keppel.ErrUnsupported.With(msg).WithStatus(http.StatusMethodNotAllowed).WriteAsRegistryV2ResponseTo(w, r)
		return
	}

	// forbid pushing during deletion
	if account.IsDeleting {
		keppel.ErrUnsupported.With("account is being deleted").WithStatus(http.StatusMethodNotAllowed).WriteAsRegistryV2ResponseTo(w, r)
		return
	}

	// read manifest from request
	manifestBytes, err := io.ReadAll(r.Body)
	if respondWithError(w, r, err) {
		return
	}

	tagPolicies, err := api.GetTagPolicies(ctx, a.db, *account)
	if respondWithError(w, r, err) {
		return
	}

	// validate and store manifest
	ref := models.ParseManifestReference(pathrouter.VariableValue(r, "reference"))
	incomingManifest := processor.IncomingManifest{
		Reference: ref,
		MediaType: r.Header.Get("Content-Type"),
		Contents:  manifestBytes,
		PushedAt:  a.timeNow(),
	}
	manifest, err := a.processor().ValidateAndStoreManifest(ctx, *account, *repo, incomingManifest, tagPolicies, keppel.AuditContext{
		UserIdentity: authz.UserIdentity,
		Request:      r,
	})
	if respondWithError(w, r, err) {
		logg.Debug("rejected invalid %s manifest in %s: %q", incomingManifest.MediaType, repo.FullName(), string(incomingManifest.Contents))
		return
	}

	// count the push
	l := prometheus.Labels{"account": string(account.Name), "auth_tenant_id": account.AuthTenantID, "method": "registry-api"}
	api.ManifestsPushedCounter.With(l).Inc()

	w.Header().Set("Content-Length", "0")
	w.Header().Set("Docker-Content-Digest", manifest.Digest.String())
	w.Header().Set("Location", fmt.Sprintf("/v2/%s/manifests/%s", getRepoNameForURLPath(*repo, authz), manifest.Digest))
	if manifest.SubjectDigest != "" {
		w.Header().Set("Oci-Subject", manifest.SubjectDigest.String())
	}
	w.WriteHeader(http.StatusCreated)
}
