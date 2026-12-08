// SPDX-FileCopyrightText: 2020 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	celTypes "cel.dev/cel-go/common/types"
	"github.com/opencontainers/go-digest"
	imagespecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sapcc/go-api-declarations/cadf"
	"github.com/sapcc/go-bits/audittools"
	"github.com/sapcc/go-bits/errext"
	"github.com/sapcc/go-bits/logg"
	"github.com/sapcc/go-bits/sqlext"
	imageManifest "go.podman.io/image/v5/manifest"
	"go.xyrillian.de/gg/gsql"
	"go.xyrillian.de/gg/oblast"
	. "go.xyrillian.de/gg/option"

	"github.com/sapcc/keppel/internal/auth"
	"github.com/sapcc/keppel/internal/client"
	peerclient "github.com/sapcc/keppel/internal/client/peer"
	"github.com/sapcc/keppel/internal/keppel"
	"github.com/sapcc/keppel/internal/models"
)

// IncomingManifest contains information about a manifest uploaded by the user
// (or downloaded from a peer registry in the case of replication).
type IncomingManifest struct {
	Reference models.ManifestReference
	MediaType string
	Contents  []byte
	PushedAt  time.Time // usually time.Now(), but can be different in unit tests
}

var checkManifestExistsQuery = sqlext.SimplifyWhitespace(`
	SELECT COUNT(*) > 0 FROM manifests WHERE repo_id = $1 AND digest = $2
`)
var checkTagExistsQuery = sqlext.SimplifyWhitespace(`
	SELECT COUNT(*) > 0 FROM tags WHERE repo_id = $1 AND name = $2
`)
var checkTagExistsAtSameDigestQuery = sqlext.SimplifyWhitespace(`
	SELECT COUNT(*) > 0 FROM tags WHERE repo_id = $1 AND name = $2 AND digest = $3
`)

// ValidateAndStoreManifest validates the given manifest and stores it under the
// given reference. If the reference is a digest, it is validated. Otherwise, a
// tag with that name is created that points to the new manifest.
func (p *Processor) ValidateAndStoreManifest(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, m IncomingManifest, tagPolicies []keppel.TagPolicy, actx keppel.AuditContext) (*models.Manifest, error) {
	// check if the objects we want to create already exist in the database; this
	// check is not 100% reliable since it does not run in the same transaction as
	// the actual upsert, so results should be taken with a grain of salt; but the
	// result is accurate enough to avoid most duplicate audit events
	contentsDigest := digest.Canonical.FromBytes(m.Contents)
	manifestExistsAlready, err := oblast.SelectOne[bool](ctx, p.db, checkManifestExistsQuery, repo.ID, contentsDigest.String())
	if err != nil {
		return nil, err
	}
	logg.Debug("ValidateAndStoreManifest: in repository %d, manifest %s already exists = %t", repo.ID, contentsDigest, manifestExistsAlready)

	var tagExistsWithSameDigest bool
	if m.Reference.IsTag() {
		tagExists, err := oblast.SelectOne[bool](ctx, p.db, checkTagExistsQuery, repo.ID, m.Reference.Tag)
		if err != nil {
			return nil, err
		}
		if tagExists {
			logg.Debug("ValidateAndStoreManifest: in repository %d, tag %s @%s already exists = %t", repo.ID, m.Reference.Tag, contentsDigest, tagExists)
		}
		tagExistsWithSameDigest, err = oblast.SelectOne[bool](ctx, p.db, checkTagExistsAtSameDigestQuery, repo.ID, m.Reference.Tag, contentsDigest.String())
		if err != nil {
			return nil, err
		}
		if tagExistsWithSameDigest {
			logg.Debug("ValidateAndStoreManifest: in repository %d, tag %s @%s already exists with same digest = %t", repo.ID, m.Reference.Tag, contentsDigest, tagExistsWithSameDigest)
		}

		for _, tagPolicy := range tagPolicies {
			if tagPolicy.MatchesRepository(repo.Name) && tagPolicy.MatchesTags([]string{m.Reference.Tag}) {
				switch {
				case tagPolicy.BlockPush:
					return nil, keppel.ErrDenied.With("cannot push tag %q as it is forbidden by a tag_policy", m.Reference.Tag).WithStatus(http.StatusConflict)
				case tagPolicy.BlockOverwrite && tagExists && !tagExistsWithSameDigest:
					return nil, keppel.ErrDenied.With("cannot overwrite tag %q as it is protected by a tag_policy", m.Reference.Tag).WithStatus(http.StatusConflict)
				}
			}
		}
	}

	// the quota check can be skipped if we are sure that we won't need to insert
	// a new row into the manifests table
	if !manifestExistsAlready {
		err = p.checkQuotaForManifestPush(ctx, account)
		if err != nil {
			return nil, err
		}
	}

	manifest := &models.Manifest{
		//NOTE: .Digest and .SizeBytes are computed by validateAndStoreManifestCommon()
		RepositoryID:     repo.ID,
		MediaType:        m.MediaType,
		PushedAt:         m.PushedAt,
		NextValidationAt: m.PushedAt.Add(models.ManifestValidationInterval),
	}
	if m.Reference.IsDigest() {
		// allow validateAndStoreManifestCommon() to validate the user-supplied
		// digest against the actual manifest data
		manifest.Digest = m.Reference.Digest
	}
	err = p.validateAndStoreManifestCommon(ctx, account, repo, manifest, NewBytesWithDigest(m.Contents), validateAndStoreManifestOpts{
		IsBeingPushed: true,
		ActionBeforeCommit: func(tx *gsql.Tx) error {
			if m.Reference.IsTag() {
				err = upsertTag(ctx, tx, models.Tag{
					RepositoryID: repo.ID,
					Name:         m.Reference.Tag,
					Digest:       manifest.Digest,
					PushedAt:     m.PushedAt,
				})
				if err != nil {
					return err
				}
			}

			// after making all DB changes, but before committing the DB transaction,
			// write the manifest into the backend
			return p.sd.WriteManifest(ctx, account, repo.Name, manifest.Digest, m.Contents)
		},
	})
	if err != nil {
		return nil, err
	}

	// submit audit events, but only if we are reasonably sure that we actually
	// inserted a new manifest and/or changed a tag (without this restriction, we
	// would log an audit event everytime a manifest is validated or a tag is
	// synced; before the introduction of this check, we generated millions of
	// useless audit events per month)
	if userInfo := actx.UserIdentity.UserInfo(); userInfo != nil {
		record := func(target audittools.Target) {
			p.auditor.Record(audittools.Event{
				Time:       p.timeNow(),
				Request:    actx.Request,
				User:       userInfo,
				ReasonCode: http.StatusOK,
				Action:     cadf.CreateAction,
				Target:     target,
			})
		}
		if !manifestExistsAlready {
			record(auditManifest{
				Account:    account,
				Repository: repo,
				Digest:     manifest.Digest,
			})
		}
		if m.Reference.IsTag() && !tagExistsWithSameDigest {
			record(auditTag{
				Account:    account,
				Repository: repo,
				Digest:     manifest.Digest,
				TagName:    m.Reference.Tag,
			})
		}
	}
	return manifest, nil
}

// ValidateExistingManifest validates the given manifest that already exists in the DB.
func (p *Processor) ValidateExistingManifest(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, manifest *models.Manifest, tagPolicies []keppel.TagPolicy, actx keppel.AuditContext) error {
	manifestBytes, err := p.sd.ReadManifestForValidation(ctx, account, repo.Name, manifest.Digest)
	// If we cannot find the manifest and the account is a replication from somewhere else try to get it from there
	if errors.Is(err, keppel.NotFoundInStorageError{}) && account.IsReplica() {
		var replicationErr error
		manifest, manifestBytes, replicationErr = p.ReplicateManifestAndReferrers(ctx, account, repo, models.ManifestReference{Digest: manifest.Digest}, tagPolicies, nil, nil, actx)
		if replicationErr != nil {
			return fmt.Errorf("%w (additional error while trying to self-heal by replicating this manifest: %w)", err, replicationErr)
		}
		err = nil
	}
	if err != nil {
		return err
	}

	err = p.validateAndStoreManifestCommon(ctx, account, repo, manifest, NewBytesWithDigest(manifestBytes),
		validateAndStoreManifestOpts{},
	)
	// If validation fails because a manifest or blob referenced by this manifest is missing,
	// and the account is being replicated from somewhere else, try to self-heal by re-replicating from upstream.
	if err != nil && account.IsReplica() && isMissingReferenceError(err) {
		_, _, replicationErr := p.ReplicateManifestAndReferrers(ctx, account, repo, models.ManifestReference{Digest: manifest.Digest}, tagPolicies, nil, nil, actx)
		if replicationErr != nil {
			return fmt.Errorf("%w (additional error while trying to self-heal by replicating this manifest: %w)", err, replicationErr)
		}
		return nil
	}
	return err
}

// isMissingReferenceError returns true if the given error indicates that a manifest
// or blob referenced by the manifest being validated is missing
func isMissingReferenceError(err error) bool {
	if rerr, ok := errext.As[*keppel.RegistryV2Error](err); ok {
		return rerr.Code == keppel.ErrManifestUnknown || rerr.Code == keppel.ErrManifestBlobUnknown
	}
	return false
}

type validateAndStoreManifestOpts struct {
	IsBeingPushed      bool // only set when the manifest is pushed, not when it is later validated
	ActionBeforeCommit func(*gsql.Tx) error
}

func (p *Processor) validateAndStoreManifestCommon(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, manifest *models.Manifest, manifestBytes BytesWithDigest, opts validateAndStoreManifestOpts) error {
	// parse manifest
	manifestParsed, err := keppel.ParseManifest(manifest.MediaType, manifestBytes.Bytes())
	if err != nil {
		return keppel.ErrManifestInvalid.With(err.Error())
	}
	if manifest.Digest != "" && manifestBytes.Digest() != manifest.Digest {
		return keppel.ErrDigestInvalid.With("actual manifest digest is " + manifestBytes.Digest().String())
	}

	// fill in the fields of `manifest` that ValidateAndStoreManifest() could not fill in yet
	manifest.Digest = manifestBytes.Digest()
	// ^ Those two should be the same already, but if in doubt, we trust the
	// parser more than the user input.
	manifest.SizeBytes = keppel.AtLeastZero(manifestBytes.Len())
	for _, desc := range manifestParsed.BlobReferences() {
		manifest.SizeBytes += keppel.AtLeastZero(desc.Size)
	}

	return p.db.WithinTransaction(ctx, nil, func(tx *gsql.Tx) error {
		refsInfo, err := findManifestReferencedObjects(ctx, tx, account, repo, manifestParsed)
		if err != nil {
			return err
		}
		manifest.SizeBytes += refsInfo.SumChildSizes

		configInfo, err := parseManifestConfig(ctx, tx, p.sd, account, manifestParsed)
		if err != nil {
			return err
		}

		// enforce account-specific validation rules only when pushing
		// (not when validating at a later point in time, the validation rule could have been changed by then)
		// and on manifest, but not list manifest
		validationRequired := opts.IsBeingPushed && account.RuleForManifest != "" &&
			manifest.MediaType != imageManifest.DockerV2ListMediaType && manifest.MediaType != imagespecs.MediaTypeImageIndex
		if validationRequired {
			env, ast, err := keppel.BuildManifestValidationAST(account.RuleForManifest)
			if err != nil {
				return err
			}
			prg, err := env.Program(ast)
			if err != nil {
				return err
			}
			layers := []map[string]any{}
			for _, mlayer := range manifestParsed.FindImageLayerBlobs() {
				layers = append(layers, map[string]any{
					"annotations": mlayer.Annotations,
					"media_type":  mlayer.MediaType,
				})
			}
			evalInput := map[string]any{
				"labels":     configInfo.Labels,
				"media_type": manifest.MediaType,
				"layers":     layers,
				"repo_name":  repo.Name,
			}
			out, _, err := prg.Eval(evalInput)
			if err != nil {
				return err
			}
			if out != celTypes.True {
				evalInputJSON, err := json.Marshal(evalInput)
				var msg string
				if err == nil {
					msg = fmt.Sprintf("manifest upload %s does not satisfy validation rule: %s", evalInputJSON, account.RuleForManifest)
				} else {
					msg = "<could not marshal eval input to JSON>"
				}

				return keppel.ErrManifestInvalid.With(msg)
			}
		}

		// for plain manifests, we report the labels from the manifest config; for
		// list manifests (which do not have a config), we instead report all the
		// labels that the constituent manifests agree on
		reportedLabels := configInfo.Labels
		if manifest.MediaType == imageManifest.DockerV2ListMediaType || manifest.MediaType == imagespecs.MediaTypeImageIndex {
			reportedLabels = refsInfo.CommonLabels
		}
		if len(reportedLabels) > 0 {
			labelsJSON, err := json.Marshal(reportedLabels)
			if err != nil {
				return err
			}
			manifest.LabelsJSON = string(labelsJSON)
		} else {
			manifest.LabelsJSON = ""
		}

		annotations := manifestParsed.GetAnnotations()
		if len(annotations) > 0 {
			annotationsJSON, err := json.Marshal(annotations)
			if err != nil {
				return err
			}
			manifest.AnnotationsJSON = string(annotationsJSON)
		} else {
			manifest.AnnotationsJSON = ""
		}

		manifest.MinLayerCreatedAt = keppel.MinMaybeTime(refsInfo.MinCreationTime, configInfo.MinCreationTime)
		manifest.MaxLayerCreatedAt = keppel.MaxMaybeTime(refsInfo.MaxCreationTime, configInfo.MaxCreationTime)

		// backfill information incase the manifest was uploaded before we supported them
		manifest.ArtifactType = manifestParsed.GetArtifactType()
		if subject := manifestParsed.GetSubject(); subject != nil {
			manifest.SubjectDigest = subject.Digest
		}

		// create or update database entries
		err = upsertManifest(ctx, tx, *manifest, manifestBytes.Bytes(), p.timeNow())
		if err != nil {
			return err
		}
		err = maintainManifestBlobRefs(tx, *manifest, refsInfo.BlobRefs)
		if err != nil {
			return err
		}
		err = maintainManifestManifestRefs(tx, *manifest, refsInfo.ManifestDigests)
		if err != nil {
			return err
		}

		if opts.ActionBeforeCommit != nil {
			err = opts.ActionBeforeCommit(tx)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

type blobRef struct {
	ID        int64
	MediaType string
}

// Accumulated information about all the manifests and blobs referenced by a specific manifest.
type manifestRefsInfo struct {
	BlobRefs        []blobRef
	ManifestDigests []string
	CommonLabels    map[string]string
	MinCreationTime Option[time.Time]
	MaxCreationTime Option[time.Time]
	SumChildSizes   uint64
}

func findManifestReferencedObjects(ctx context.Context, tx *gsql.Tx, account models.ReducedAccount, repo models.ReducedRepository, manifest keppel.ParsedManifest) (result manifestRefsInfo, err error) {
	// ensure that we don't insert duplicate entries into `blobRefs` and `manifestDigests`
	wasHandled := make(map[digest.Digest]bool)

	// for all blobs referenced by this manifest...
	for _, layerInfo := range manifest.BlobReferences() {
		if wasHandled[layerInfo.Digest] {
			continue
		}
		wasHandled[layerInfo.Digest] = true

		// check that the blob exists
		blob, err := keppel.FindBlobByRepository(ctx, tx, layerInfo.Digest, repo)
		if errors.Is(err, sql.ErrNoRows) {
			return manifestRefsInfo{}, keppel.ErrManifestBlobUnknown.With("").WithDetail(layerInfo.Digest.String())
		}
		if err != nil {
			return manifestRefsInfo{}, err
		}

		// check that the blob size matches what the manifest says
		if blob.SizeBytes != keppel.AtLeastZero(layerInfo.Size) {
			msg := fmt.Sprintf(
				"manifest references blob %s with %d bytes, but blob actually contains %d bytes",
				layerInfo.Digest, layerInfo.Size, blob.SizeBytes)
			return manifestRefsInfo{}, keppel.ErrManifestInvalid.With(msg)
		}
		result.BlobRefs = append(result.BlobRefs, blobRef{blob.ID, layerInfo.MediaType})
	}

	// for all manifests referenced by this manifest...
	for idx, desc := range manifest.ManifestReferences(account.PlatformFilter) {
		if wasHandled[desc.Digest] {
			continue
		}
		wasHandled[desc.Digest] = true

		// check that the child manifest exists
		manifest, err := keppel.FindManifest(ctx, tx, repo, desc.Digest)
		if errors.Is(err, sql.ErrNoRows) {
			return manifestRefsInfo{}, keppel.ErrManifestUnknown.With("").WithDetail(desc.Digest.String())
		}
		if err != nil {
			return manifestRefsInfo{}, err
		}

		// compute the set of label values that all child manifests agree on
		var labels map[string]string
		if manifest.LabelsJSON != "" {
			err := json.Unmarshal([]byte(manifest.LabelsJSON), &labels)
			if err != nil {
				return manifestRefsInfo{}, err
			}
		}
		if idx == 0 {
			// start with the labels of the first child manifest
			result.CommonLabels = labels
		} else {
			// for each other child manifest, drop the labels where values do not match
			for key, thisValue := range labels {
				commonValue, exists := result.CommonLabels[key]
				if exists && commonValue != thisValue {
					delete(result.CommonLabels, key)
				}
			}
		}

		// compute aggregate information for all child manifests
		result.ManifestDigests = append(result.ManifestDigests, desc.Digest.String())
		result.MinCreationTime = keppel.MinMaybeTime(result.MinCreationTime, manifest.MinLayerCreatedAt)
		result.MaxCreationTime = keppel.MaxMaybeTime(result.MaxCreationTime, manifest.MaxLayerCreatedAt)
		result.SumChildSizes += manifest.SizeBytes
	}

	return result, nil
}

// Information about a manifest's config blob.
type manifestConfigInfo struct {
	Labels          map[string]string
	MinCreationTime Option[time.Time] // across all layers
	MaxCreationTime Option[time.Time] // across all layers
}

// Returns the list of missing labels, or nil if everything is ok.
func parseManifestConfig(ctx context.Context, tx *gsql.Tx, sd keppel.StorageDriver, account models.ReducedAccount, manifest keppel.ParsedManifest) (result manifestConfigInfo, err error) {
	// is this manifest an image that has labels?
	configBlob := manifest.FindImageConfigBlob()
	if configBlob == nil || configBlob.MediaType != imagespecs.MediaTypeImageConfig && configBlob.MediaType != imageManifest.DockerV2Schema2ConfigMediaType {
		return manifestConfigInfo{}, nil
	}

	// load the config blob
	storageID, err := oblast.SelectOne[string](ctx, tx,
		`SELECT storage_id FROM blobs WHERE account_name = $1 AND digest = $2`,
		account.Name, configBlob.Digest.String(),
	)
	if err != nil {
		return manifestConfigInfo{}, err
	}
	if storageID == "" {
		return manifestConfigInfo{}, keppel.ErrManifestBlobUnknown.With("").WithDetail(configBlob.Digest.String())
	}
	blobReader, err := sd.ReadBlob(ctx, account, storageID)
	if err != nil {
		return manifestConfigInfo{}, err
	}
	defer blobReader.Close()

	// the Docker v2 and OCI formats are very similar; they're both JSON and have
	// the labels in the same place, so we can use a single code path for both
	var data struct {
		Config struct {
			Labels map[string]string `json:"labels"`
		} `json:"config"`
		History []struct {
			Created Option[time.Time] `json:"created"`
		} `json:"history"`
	}
	err = json.NewDecoder(blobReader).Decode(&data)
	if err != nil {
		return manifestConfigInfo{}, err
	}
	result.Labels = data.Config.Labels

	// collect layer creation times (but ignore layers with a creation timestamp
	// equal to the Unix epoch, like for distroless [1], since such timestamps
	// are caused by a reproducible build and not indicative of the actual build
	// time)
	//
	// NOTE: Check was extended from `.Unix() != 0` to `.Unix() > 0` because we now
	// observed distroless images with a timestamp around year 0.
	//
	// [1] Ref: <https://github.com/GoogleContainerTools/distroless/issues/112>
	for _, v := range data.History {
		if v.Created.IsSomeAnd(func(t time.Time) bool { return t.Unix() > 0 }) {
			result.MinCreationTime = keppel.MinMaybeTime(result.MinCreationTime, v.Created)
			result.MaxCreationTime = keppel.MaxMaybeTime(result.MaxCreationTime, v.Created)
		}
	}

	return result, nil
}

var upsertManifestQuery = sqlext.SimplifyWhitespace(`
	INSERT INTO manifests (repo_id, digest, media_type, size_bytes, pushed_at, next_validation_at, labels_json, min_layer_created_at, max_layer_created_at, annotations_json, artifact_type, subject_digest)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	ON CONFLICT (repo_id, digest) DO UPDATE
		SET size_bytes = EXCLUDED.size_bytes, next_validation_at = EXCLUDED.next_validation_at, labels_json = EXCLUDED.labels_json,
		min_layer_created_at = EXCLUDED.min_layer_created_at, max_layer_created_at = EXCLUDED.max_layer_created_at,
		annotations_json = EXCLUDED.annotations_json, artifact_type = EXCLUDED.artifact_type, subject_digest = EXCLUDED.subject_digest
`)

var upsertManifestContentQuery = sqlext.SimplifyWhitespace(`
	INSERT INTO manifest_contents (repo_id, digest, content)
	VALUES ($1, $2, $3)
	ON CONFLICT (repo_id, digest) DO UPDATE
		SET content = EXCLUDED.content
`)

var upsertManifestSecurityInfo = sqlext.SimplifyWhitespace(`
	INSERT INTO trivy_security_info (repo_id, digest, vuln_status, message, next_check_at)
	VALUES ($1, $2, $3, $4, $5)
	ON CONFLICT DO NOTHING
`)

func upsertManifest(ctx context.Context, db gsql.Handle, m models.Manifest, manifestBytes []byte, timeNow time.Time) error {
	_, err := gsql.Exec(ctx, db, upsertManifestQuery, m.RepositoryID, m.Digest, m.MediaType, m.SizeBytes, m.PushedAt, m.NextValidationAt, m.LabelsJSON, m.MinLayerCreatedAt, m.MaxLayerCreatedAt, m.AnnotationsJSON, m.ArtifactType, m.SubjectDigest)
	if err != nil {
		return err
	}
	_, err = gsql.Exec(ctx, db, upsertManifestContentQuery, m.RepositoryID, m.Digest, manifestBytes)
	if err != nil {
		return err
	}

	_, err = gsql.Exec(ctx, db, upsertManifestSecurityInfo, m.RepositoryID, m.Digest, models.PendingVulnerabilityStatus, "", timeNow)
	return err
}

var upsertTagQuery = sqlext.SimplifyWhitespace(`
	INSERT INTO tags (repo_id, name, digest, pushed_at)
	VALUES ($1, $2, $3, $4)
	ON CONFLICT (repo_id, name) DO UPDATE
		SET digest = EXCLUDED.digest,
			-- only set "pushed_at" when the tag is actually moving to a different manifest
			pushed_at = (CASE WHEN tags.digest = EXCLUDED.digest THEN tags.pushed_at ELSE EXCLUDED.pushed_at END),
			-- merge "last_pulled_at" when staying on the same manifest, otherwise use only new value
			last_pulled_at = (CASE WHEN tags.digest = EXCLUDED.digest THEN GREATEST(tags.last_pulled_at, EXCLUDED.last_pulled_at) ELSE EXCLUDED.last_pulled_at END)
`)

func upsertTag(ctx context.Context, db gsql.Handle, t models.Tag) error {
	_, err := gsql.Exec(ctx, db, upsertTagQuery, t.RepositoryID, t.Name, t.Digest, t.PushedAt)
	return err
}

func maintainManifestBlobRefs(tx *gsql.Tx, m models.Manifest, referencedBlobs []blobRef) error {
	// maintain media type on blobs (we have no way of knowing the media type of a
	// blob when it gets uploaded by itself, but manifests always include the
	// media type of each blob referenced therein; therefore now is our only
	// chance to persist this information for future use)
	query := `UPDATE blobs SET media_type = $1 WHERE id = $2 AND media_type != $1`
	err := sqlext.WithPreparedStatement(tx, query, func(stmt *sql.Stmt) error {
		for _, blobRef := range referencedBlobs {
			_, err := stmt.Exec(blobRef.MediaType, blobRef.ID)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	// find existing manifest_blob_refs entries for this manifest
	isExistingBlobIDRef := make(map[int64]bool)
	query = `SELECT blob_id FROM manifest_blob_refs WHERE repo_id = $1 AND digest = $2`
	err = sqlext.ForeachRow(tx, query, []any{m.RepositoryID, m.Digest}, func(rows *sql.Rows) error {
		var blobID int64
		err := rows.Scan(&blobID)
		isExistingBlobIDRef[blobID] = true
		return err
	})
	if err != nil {
		return err
	}

	// create missing manifest_blob_refs
	if len(referencedBlobs) > 0 {
		err = sqlext.WithPreparedStatement(tx,
			`INSERT INTO manifest_blob_refs (repo_id, digest, blob_id) VALUES ($1, $2, $3)`,
			func(stmt *sql.Stmt) error {
				for _, blobRef := range referencedBlobs {
					if isExistingBlobIDRef[blobRef.ID] {
						delete(isExistingBlobIDRef, blobRef.ID) // see below for why we do this
						continue
					}

					_, err := stmt.Exec(m.RepositoryID, m.Digest, blobRef.ID)
					if err != nil {
						return err
					}
				}
				return nil
			},
		)
		if err != nil {
			return err
		}
	}

	// delete superfluous manifest_blob_refs (because we deleted from
	// `isExistingBlobIDRef` in the previous loop, all entries left in it are
	// definitely not in `referencedBlobIDs` and therefore need to be deleted)
	if len(isExistingBlobIDRef) > 0 {
		err = sqlext.WithPreparedStatement(tx,
			`DELETE FROM manifest_blob_refs WHERE repo_id = $1 AND digest = $2 AND blob_id = $3`,
			func(stmt *sql.Stmt) error {
				for blobID := range isExistingBlobIDRef {
					_, err := stmt.Exec(m.RepositoryID, m.Digest, blobID)
					if err != nil {
						return err
					}
				}
				return nil
			},
		)
		if err != nil {
			return err
		}
	}

	return nil
}

func maintainManifestManifestRefs(tx *gsql.Tx, m models.Manifest, referencedManifestDigests []string) error {
	// find existing manifest_manifest_refs entries for this manifest
	isExistingManifestDigestRef := make(map[string]bool)
	query := `SELECT child_digest FROM manifest_manifest_refs WHERE repo_id = $1 AND parent_digest = $2`
	err := sqlext.ForeachRow(tx, query, []any{m.RepositoryID, m.Digest}, func(rows *sql.Rows) error {
		var childDigest string
		err := rows.Scan(&childDigest)
		isExistingManifestDigestRef[childDigest] = true
		return err
	})
	if err != nil {
		return err
	}

	// create missing manifest_manifest_refs
	if len(referencedManifestDigests) > 0 {
		err = sqlext.WithPreparedStatement(tx,
			`INSERT INTO manifest_manifest_refs (repo_id, parent_digest, child_digest) VALUES ($1, $2, $3)`,
			func(stmt *sql.Stmt) error {
				for _, childDigest := range referencedManifestDigests {
					if isExistingManifestDigestRef[childDigest] {
						delete(isExistingManifestDigestRef, childDigest) // see below for why we do this
						continue
					}

					_, err := stmt.Exec(m.RepositoryID, m.Digest, childDigest)
					if err != nil {
						return err
					}
				}
				return nil
			},
		)
		if err != nil {
			return err
		}
	}

	// delete superfluous manifest_manifest_refs (because we deleted from
	// `isExistingManifestDigestRef` in the previous loop, all entries left in it
	// are definitely not in `referencedManifestDigests` and therefore need to be
	// deleted)
	if len(isExistingManifestDigestRef) > 0 {
		err = sqlext.WithPreparedStatement(tx,
			`DELETE FROM manifest_manifest_refs WHERE repo_id = $1 AND parent_digest = $2 AND child_digest = $3`,
			func(stmt *sql.Stmt) error {
				for childDigest := range isExistingManifestDigestRef {
					_, err := stmt.Exec(m.RepositoryID, m.Digest, childDigest)
					if err != nil {
						return err
					}
				}
				return nil
			},
		)
		if err != nil {
			return err
		}
	}

	return nil
}

// UpstreamManifestMissingError is returned from ReplicateManifest when a
// manifest is legitimately nonexistent on upstream (i.e. returning a valid 404 error in the correct format).
type UpstreamManifestMissingError struct {
	Ref   models.ManifestReference
	Inner error
}

// Error implements the builtin/error interface.
func (e UpstreamManifestMissingError) Error() string {
	return e.Inner.Error()
}

// Unwrap implements the builtin/error interface.
func (e UpstreamManifestMissingError) Unwrap() error {
	return e.Inner
}

// ReplicateManifestAndReferrers replicates a manifest and discovers its referrers.
// Discovery is best-effort and only performed for the requested manifest.
// A non-nil referrers map supplies batched peer discovery instead of live listings.
func (p *Processor) ReplicateManifestAndReferrers(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, reference models.ManifestReference, tagPolicies []keppel.TagPolicy, referrers map[digest.Digest][]digest.Digest, discovered map[digest.Digest]bool, actx keppel.AuditContext) (*models.Manifest, []byte, error) {
	manifest, manifestBytes, err := p.ReplicateManifest(ctx, account, repo, reference, tagPolicies, actx)
	if err != nil {
		return nil, nil, err
	}

	err = p.ReplicateReferrers(ctx, account, repo, manifest.Digest, tagPolicies, referrers, discovered, actx)
	if err != nil {
		// Referrer replication is best-effort; manifest sync will retry and report failures.
		logg.Error("while replicating referrers of manifest %s in repo %s: %s", manifest.Digest, repo.FullName(), err.Error())
	}
	return manifest, manifestBytes, nil
}

// ReplicateManifest replicates the manifest and its required dependencies from
// its account's upstream registry, without discovering referrers.
// On success, the manifest's metadata and contents are returned.
func (p *Processor) ReplicateManifest(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, reference models.ManifestReference, tagPolicies []keppel.TagPolicy, actx keppel.AuditContext) (*models.Manifest, []byte, error) {
	// when replicating from another Keppel, include a hint about the type of requesting user
	// (cf. usage of this header in internal/api/registry for why this is necessary)
	var extraHeaders http.Header
	if account.UpstreamPeerHostName != "" {
		extraHeaders = make(http.Header)
		extraHeaders.Set("X-Keppel-Requesting-User-Type", actx.UserIdentity.UserType().String())
	}

	manifestBytes, manifestMediaType, err := p.downloadManifestViaInboundCache(ctx, account, repo, reference, extraHeaders)
	if err != nil {
		if errorIsManifestNotFound(err) {
			return nil, nil, UpstreamManifestMissingError{reference, err}
		}
		return nil, nil, err
	}

	// parse the manifest to discover references to other manifests and blobs
	manifestParsed, err := keppel.ParseManifest(manifestMediaType, manifestBytes)
	if err != nil {
		return nil, nil, keppel.ErrManifestInvalid.With(err.Error())
	}

	// replicate referenced manifests recursively if required
	for _, desc := range manifestParsed.ManifestReferences(account.PlatformFilter) {
		_, err := keppel.FindManifest(ctx, p.db, repo, desc.Digest)
		if errors.Is(err, sql.ErrNoRows) {
			_, _, err = p.ReplicateManifest(ctx, account, repo, models.ManifestReference{Digest: desc.Digest}, tagPolicies, actx)
		}
		if err != nil {
			return nil, nil, err
		}
	}

	// mark all missing blobs as pending replication
	for _, layerInfo := range manifestParsed.BlobReferences() {
		// mark referenced blobs as pending replication if not replicated yet
		blob, err := p.FindBlobOrInsertUnbackedBlob(ctx, layerInfo, account.Name)
		if err != nil {
			return nil, nil, err
		}
		// also ensure that the blob is mounted in this repo (this is also
		// important if the blob exists; it may only have been replicated in a
		// different repo)
		err = keppel.MountBlobIntoRepo(ctx, p.db, blob, repo)
		if err != nil {
			return nil, nil, err
		}
	}

	// if the manifest is an image, we need to replicate the image configuration
	// blob immediately because ValidateAndStoreManifest() uses it for validation
	// purposes
	configBlobDesc := manifestParsed.FindImageConfigBlob()
	if configBlobDesc != nil {
		configBlob, err := keppel.FindBlobByAccountName(ctx, p.db, configBlobDesc.Digest, account.Name)
		if err != nil {
			return nil, nil, err
		}
		if configBlob.StorageID == "" {
			_, err = p.ReplicateBlob(ctx, configBlob, account, repo, nil)
			if err != nil {
				return nil, nil, err
			}
		}
	}

	manifest, err := p.ValidateAndStoreManifest(ctx, account, repo, IncomingManifest{
		Reference: reference,
		MediaType: manifestMediaType,
		Contents:  manifestBytes,
		PushedAt:  p.timeNow(),
	}, tagPolicies, actx)
	if err != nil {
		return nil, nil, err
	}

	return manifest, manifestBytes, nil
}

// ReplicateReferrers discovers and replicates missing manifests whose Subject
// points to a manifest already stored in this repository.
// A non-nil referrers map supplies batched peer discovery instead of live listings.
// discovered optionally tracks completed discovery within a single repository sync.
func (p *Processor) ReplicateReferrers(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, subjectDigest digest.Digest, tagPolicies []keppel.TagPolicy, referrers map[digest.Digest][]digest.Digest, discovered map[digest.Digest]bool, actx keppel.AuditContext) error {
	if discovered[subjectDigest] {
		return nil
	}

	var referrerDigests []digest.Digest
	if referrers != nil {
		referrerDigests = referrers[subjectDigest]
	} else {
		discoveryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		c, err := p.getRepoClientForUpstream(discoveryCtx, account, repo)
		if err != nil {
			return err
		}
		descriptors, err := c.DownloadReferrers(discoveryCtx, subjectDigest)
		if err != nil {
			return fmt.Errorf("cannot list referrers of manifest %s in repo %s: %w", subjectDigest, repo.FullName(), err)
		}
		for _, desc := range descriptors {
			referrerDigests = append(referrerDigests, desc.Digest)
		}
	}

	var errs errext.ErrorSet
	for _, referrerDigest := range referrerDigests {
		_, err := keppel.FindManifest(ctx, p.db, repo, referrerDigest)
		if errors.Is(err, sql.ErrNoRows) {
			ref := models.ManifestReference{Digest: referrerDigest}
			_, _, err = p.ReplicateManifest(ctx, account, repo, ref, tagPolicies, actx)
			// A referrer may be deleted after discovery, do not fail the entire replication just because of that
			if err404, ok := errext.As[UpstreamManifestMissingError](err); ok && err404.Ref == ref {
				continue
			}
		}
		if err != nil {
			if rerr, ok := errext.As[*keppel.RegistryV2Error](err); ok && rerr.Code == keppel.ErrManifestInvalid {
				logg.Error("while replicating referrer %s in repo %s: %s", referrerDigest, repo.FullName(), err.Error())
				continue
			}
			errs.Add(fmt.Errorf("while replicating referrer %s: %w", referrerDigest, err))
		}
	}
	if !errs.IsEmpty() {
		return errors.New(errs.Join(", "))
	}
	if discovered != nil {
		discovered[subjectDigest] = true
	}
	return nil
}

// CheckManifestOnPrimary checks if the given manifest exists on its account's
// upstream registry. If not, false is returned, An error is returned only if
// the account is not a replica, or if the upstream registry cannot be queried.
func (p *Processor) CheckManifestOnPrimary(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, reference models.ManifestReference) (bool, error) {
	_, _, err := p.downloadManifestViaInboundCache(ctx, account, repo, reference, nil)
	if err != nil {
		if errorIsManifestNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func errorIsManifestNotFound(err error) bool {
	if rerr, ok := errext.As[*keppel.RegistryV2Error](err); ok {
		//ErrManifestUnknown: manifest was deleted
		//ErrNameUnknown: repo was deleted
		// "NOT_FOUND": not defined by the spec, but observed in the wild with Harbor
		// "requested access to the resource is denied": similar to ErrDenied, used by ghcr.io when not token is supplied
		return rerr.Code == keppel.ErrManifestUnknown || rerr.Code == keppel.ErrNameUnknown || rerr.Code == "NOT_FOUND" || rerr.Code == "requested access to the resource is denied"
	}
	return false
}

func errorIsUpstreamRateLimit(err error) bool {
	if rerr, ok := errext.As[*keppel.RegistryV2Error](err); ok {
		return rerr.Code == keppel.ErrTooManyRequests
	}
	return false
}

// Downloads a manifest from an account's upstream using
// RepoClient.DownloadManifest(), but also takes into account the inbound cache.
func (p *Processor) downloadManifestViaInboundCache(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, ref models.ManifestReference, extraHeaders http.Header) (manifestBytes []byte, manifestMediaType string, err error) {
	c, err := p.getRepoClientForUpstream(ctx, account, repo)
	if err != nil {
		return nil, "", err
	}

	// try loading the manifest from the cache
	imageRef := models.ImageReference{
		Host:      c.Host,
		RepoName:  c.RepoName,
		Reference: ref,
	}
	labels := prometheus.Labels{"external_hostname": c.Host}
	manifestBytes, manifestMediaType, err = p.icd.LoadManifest(ctx, imageRef, p.timeNow())
	if err == nil {
		InboundManifestCacheHitCounter.With(labels).Inc()
		return manifestBytes, manifestMediaType, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, "", err
	}

	// cache miss -> download from actual upstream registry
	manifestBytes, manifestMediaType, err = c.DownloadManifest(ctx, ref, &client.DownloadManifestOpts{
		DoNotCountTowardsLastPulled: true,
		ExtraHeaders:                extraHeaders,
	})
	if err != nil && account.ExternalPeerURL != "" && errorIsUpstreamRateLimit(err) {
		// when a pull from an external registry runs into a rate limit, ask a
		// random peer to retry the pull for us; they might be successful since
		// rate limits are usually per source IP
		var ok bool
		manifestBytes, manifestMediaType, ok = p.downloadManifestViaPullDelegation(ctx, imageRef, account.ExternalPeerUserName, account.ExternalPeerPassword)
		if ok {
			err = nil
		}
	}

	if err != nil {
		return nil, "", err
	}

	// successfully downloaded manifest -> fill cache
	err = p.icd.StoreManifest(ctx, imageRef, manifestBytes, manifestMediaType, p.timeNow())
	if err != nil {
		return nil, "", err
	}

	InboundManifestCacheMissCounter.With(labels).Inc()
	return manifestBytes, manifestMediaType, nil
}

// Uses the peering API to ask another peer to downloads a manifest from an
// external registry for us. This gets used when the external registry denies
// the pull to us because we hit our rate limit.
func (p *Processor) downloadManifestViaPullDelegation(ctx context.Context, imageRef models.ImageReference, userName, password string) (respBytes []byte, contentType string, success bool) {
	// select a peer at random
	peer, err := models.PeerStore.SelectOneWhere(ctx, p.db, `use_for_pull_delegation and our_password != '' ORDER BY RANDOM() LIMIT 1`)
	if errors.Is(err, sql.ErrNoRows) {
		// no peers set up - just skip this step without logging anything
		return nil, "", false
	}
	if err != nil {
		logg.Error("while trying to select a peer for pull delegation: %s", err.Error())
		return nil, "", false
	}

	peerClient, err := peerclient.New(ctx, p.cfg, peer, auth.PeerAPIScope)
	if err != nil {
		logg.Error(err.Error())
		return nil, "", false
	}
	respBytes, contentType, err = peerClient.DownloadManifestViaPullDelegation(ctx, imageRef, userName, password)
	if err != nil {
		logg.Error(err.Error())
		return nil, "", false
	}
	return respBytes, contentType, true
}

// DeleteManifestBlockedByTagPolicyError is returned from DeleteManifest when
// the manifest cannot be deleted because it is protected by a tag policy.
type DeleteManifestBlockedByTagPolicyError struct {
	Digest digest.Digest
	Policy keppel.TagPolicy
}

func (e DeleteManifestBlockedByTagPolicyError) Error() string {
	return fmt.Sprintf("cannot delete manifest %s because it is protected by tag policy (%s)", e.Digest.String(), e.Policy.String())
}

// DeleteManifest deletes the given manifest from both the database and the
// backing storage.
//
// If the manifest does not exist, sql.ErrNoRows is returned.
func (p *Processor) DeleteManifest(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, manifestDigest digest.Digest, tagPolicies []keppel.TagPolicy, actx keppel.AuditContext) error {
	tags, err := oblast.Select[string](ctx, p.db, `SELECT name FROM tags WHERE repo_id = $1 AND digest = $2`, repo.ID, manifestDigest).Collect()
	if err != nil {
		return err
	}

	for _, tagPolicy := range tagPolicies {
		if tagPolicy.BlockDelete && tagPolicy.MatchesRepository(repo.Name) && tagPolicy.MatchesTags(tags) {
			return keppel.ErrDenied.WithError(DeleteManifestBlockedByTagPolicyError{manifestDigest, tagPolicy}).WithStatus(http.StatusConflict)
		}
	}

	securityInfo, err := keppel.GetSecurityInfo(ctx, p.db, repo.ID, manifestDigest)
	if err != nil {
		return err
	}

	result, err := gsql.Exec(ctx, p.db,
		// this also deletes tags referencing this manifest because of "ON DELETE CASCADE"
		`DELETE FROM manifests WHERE repo_id = $1 AND digest = $2`,
		repo.ID, manifestDigest)
	if err != nil {
		otherDigest, err2 := oblast.SelectOne[string](ctx, p.db,
			`SELECT parent_digest FROM manifest_manifest_refs WHERE repo_id = $1 AND child_digest = $2 LIMIT 1`,
			repo.ID, manifestDigest)
		// more than one manifest is referenced by another manifest
		if otherDigest != "" && err2 == nil {
			errMsg := fmt.Errorf("cannot delete a manifest which is referenced by the manifest %s", otherDigest)
			return keppel.ErrDenied.WithError(errMsg).WithStatus(http.StatusConflict)
		}
		// if the SELECT failed return the previous error to not shadow it
		return err
	}
	rowsDeleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsDeleted == 0 {
		return sql.ErrNoRows
	}

	// We delete in the storage *after* the deletion is durable in the DB to be
	// extra sure that we did not break any constraints (esp. manifest-manifest
	// refs and manifest-blob refs) that the DB enforces. Doing things in this
	// order might mean that, if DeleteManifest fails, we're left with a manifest
	// in the backing storage that is not referenced in the DB anymore, but this
	// is not a huge problem since the janitor can clean those up after the fact.
	// What's most important is that we don't lose any data in the backing storage
	// while it is still referenced in the DB.
	//
	// Also, the DELETE statement could fail if some concurrent process created a
	// manifest reference in the meantime. If that happens, and we have already
	// deleted the manifest in the backing storage, we've caused an inconsistency
	// that we cannot recover from.
	err = p.sd.DeleteManifest(ctx, account, repo.Name, manifestDigest)
	if err != nil {
		return err
	}
	if securityInfo.HasEnrichedReport {
		err = p.sd.DeleteTrivyReport(ctx, account, repo.Name, manifestDigest, "json")
		if err != nil && !errors.Is(err, keppel.NotFoundInStorageError{}) {
			return err
		}
	}

	if userInfo := actx.UserIdentity.UserInfo(); userInfo != nil {
		p.auditor.Record(audittools.Event{
			Time:       p.timeNow(),
			Request:    actx.Request,
			User:       userInfo,
			ReasonCode: http.StatusOK,
			Action:     cadf.DeleteAction,
			Target: auditManifest{
				Account:    account,
				Repository: repo,
				Digest:     manifestDigest,
				Tags:       tags,
			},
		})
	}

	return nil
}

// DeleteTag deletes the given tag from the database. The manifest is not deleted.
// If the tag does not exist, sql.ErrNoRows is returned.
func (p *Processor) DeleteTag(ctx context.Context, account models.ReducedAccount, repo models.ReducedRepository, tagName string, tagPolicies []keppel.TagPolicy, actx keppel.AuditContext) error {
	for _, tagPolicy := range tagPolicies {
		if tagPolicy.BlockDelete && tagPolicy.MatchesRepository(repo.Name) && tagPolicy.MatchesTags([]string{tagName}) {
			return keppel.ErrDenied.With("cannot delete tag as it is protected by a tag_policy").WithStatus(http.StatusConflict)
		}
	}

	digestStr, err := oblast.SelectOne[string](ctx, p.db,
		`DELETE FROM tags WHERE repo_id = $1 AND name = $2 RETURNING digest`,
		repo.ID, tagName)
	if err != nil {
		return err
	}
	if digestStr == "" {
		return sql.ErrNoRows
	}

	tagDigest, err := digest.Parse(digestStr)
	if err != nil {
		return err
	}

	if userInfo := actx.UserIdentity.UserInfo(); userInfo != nil {
		p.auditor.Record(audittools.Event{
			Time:       p.timeNow(),
			Request:    actx.Request,
			User:       userInfo,
			ReasonCode: http.StatusOK,
			Action:     cadf.DeleteAction,
			Target: auditTag{
				Account:    account,
				Repository: repo,
				Digest:     tagDigest,
				TagName:    tagName,
			},
		})
	}

	return nil
}

// auditManifest is an audittools.Target.
type auditManifest struct {
	Account    models.ReducedAccount
	Repository models.ReducedRepository
	Digest     digest.Digest
	Tags       []string
}

// Render implements the audittools.Target interface.
func (a auditManifest) Render() cadf.Resource {
	res := cadf.Resource{
		TypeURI:   "docker-registry/account/repository/manifest",
		Name:      fmt.Sprintf("%s@%s", a.Repository.FullName(), a.Digest),
		ID:        a.Digest.String(),
		ProjectID: a.Account.AuthTenantID,
	}

	if len(a.Tags) > 0 {
		sort.Strings(a.Tags)
		tagsJSON, _ := json.Marshal(a.Tags)
		res.Attachments = []cadf.Attachment{{
			Name:    "tags",
			TypeURI: "mime:application/json",
			Content: string(tagsJSON),
		}}
	}

	return res
}

// auditTag is an audittools.Target.
type auditTag struct {
	Account    models.ReducedAccount
	Repository models.ReducedRepository
	Digest     digest.Digest
	TagName    string
}

// Render implements the audittools.Target interface.
func (a auditTag) Render() cadf.Resource {
	return cadf.Resource{
		TypeURI:   "docker-registry/account/repository/tag",
		Name:      fmt.Sprintf("%s:%s", a.Repository.FullName(), a.TagName),
		ID:        a.Digest.String(),
		ProjectID: a.Account.AuthTenantID,
	}
}
