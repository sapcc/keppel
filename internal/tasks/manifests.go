// SPDX-FileCopyrightText: 2020 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package tasks

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	imagespecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sapcc/go-bits/errext"
	"github.com/sapcc/go-bits/jobloop"
	"github.com/sapcc/go-bits/logg"
	"github.com/sapcc/go-bits/sqlext"
	"github.com/sapcc/go-bits/syncext"
	imageManifest "go.podman.io/image/v5/manifest"
	"go.xyrillian.de/gg/gsql"
	"go.xyrillian.de/gg/oblast"
	. "go.xyrillian.de/gg/option"

	"github.com/sapcc/keppel/internal/auth"
	peerclient "github.com/sapcc/keppel/internal/client/peer"
	"github.com/sapcc/keppel/internal/keppel"
	"github.com/sapcc/keppel/internal/models"
	"github.com/sapcc/keppel/internal/processor"
)

// query that finds the next manifest to be validated
var validateManifestSearchQuery = sqlext.SimplifyWhitespace(`
	SELECT * FROM manifests WHERE next_validation_at < $1
	ORDER BY next_validation_at ASC, media_type DESC -- see below for why we sort by media_type
	LIMIT 1 -- one at a time
`)

// ^ NOTE: The sorting by media_type is completely useless in real-world
// situations since real-life manifests will always have next_validation_at timestamps
// that differ at least by some nanoseconds. But in tests, this sorting ensures
// that single-arch images get revalidated before multi-arch images, which is
// important because multi-arch images take into account the size_bytes
// attribute of their constituent images.

var validateManifestFinishQuery = sqlext.SimplifyWhitespace(`
	UPDATE manifests SET next_validation_at = $1, validation_error_message = $2
	WHERE repo_id = $3 AND digest = $4
`)

// ManifestValidationJob is a jobloop.Job. Each task validates a manifest that has not been validated for more
// than 24 hours.
//
//nolint:dupl
func (j *Janitor) ManifestValidationJob(registerer prometheus.Registerer) jobloop.Job {
	return (&jobloop.ProducerConsumerJob[models.Manifest]{
		Metadata: jobloop.JobMetadata{
			ReadableName: "manifest validation",
			CounterOpts: prometheus.CounterOpts{
				Name: "keppel_manifest_validations",
				Help: "Counter for manifest validations.",
			},
		},
		DiscoverTask: func(ctx context.Context, _ prometheus.Labels) (models.Manifest, error) {
			return models.ManifestStore.SelectOne(ctx, j.db, validateManifestSearchQuery, j.timeNow())
		},
		ProcessTask: j.validateManifest,
	}).Setup(registerer)
}

func (j *Janitor) validateManifest(ctx context.Context, manifest models.Manifest, _ prometheus.Labels) error {
	// find corresponding account and repo
	repo, err := keppel.FindRepositoryByID(ctx, j.db, manifest.RepositoryID)
	if err != nil {
		return fmt.Errorf("cannot find repo %d for manifest %s: %w", manifest.RepositoryID, manifest.Digest, err)
	}
	account, err := keppel.FindAccount(ctx, j.db, repo.AccountName)
	if err != nil {
		return fmt.Errorf("cannot find account for manifest %s/%s: %w", repo.FullName(), manifest.Digest, err)
	}
	tagPolicies, err := keppel.ParseTagPolicies(account.TagPoliciesJSON)
	if err != nil {
		return err
	}

	// if the validation succeeds, these fields will be committed
	nextValidationAt := j.timeNow().Add(j.addJitter(models.ManifestValidationInterval))
	manifest.NextValidationAt = nextValidationAt
	manifest.ValidationErrorMessage = ""

	actx := keppel.AuditContext{
		UserIdentity: janitorUserIdentity{TaskName: "manifest-validation"},
		Request:      janitorDummyRequest,
	}

	// perform validation
	err = j.processor().ValidateExistingManifest(ctx, account.Reduced(), repo.Reduced(), &manifest, tagPolicies, actx)
	if err != nil {
		// on failure, log error message and schedule next validation sooner than usual
		_, updateErr := gsql.Exec(ctx, j.db, validateManifestFinishQuery,
			j.timeNow().Add(j.addJitter(models.ManifestValidationAfterErrorInterval)),
			err.Error(), repo.ID, manifest.Digest,
		)
		if updateErr != nil {
			err = fmt.Errorf("%w (additional error encountered while recording validation error: %w)", err, updateErr)
		}
		return fmt.Errorf("while validating manifest %s in repo %s: %w", manifest.Digest, repo.FullName(), err)
	}

	// on success, reset error message and schedule next validation
	_, err = gsql.Exec(ctx, j.db, validateManifestFinishQuery,
		nextValidationAt, "", repo.ID, manifest.Digest,
	)
	return err
}

var syncManifestRepoSelectQuery = sqlext.SimplifyWhitespace(`
	SELECT r.* FROM repos r
		JOIN accounts a ON r.account_name = a.name
		WHERE (r.next_manifest_sync_at IS NULL OR r.next_manifest_sync_at < $1)
		-- only consider repos in replica accounts
		AND (a.upstream_peer_hostname != '' OR a.external_peer_url != '')
	-- repos without any syncs first, then sorted by last sync
	ORDER BY r.next_manifest_sync_at IS NULL DESC, r.next_manifest_sync_at ASC
	-- only one repo at a time
	LIMIT 1
`)

var syncManifestEnumerateRefsQuery = sqlext.SimplifyWhitespace(`
	SELECT parent_digest, child_digest FROM manifest_manifest_refs WHERE repo_id = $1
`)

var syncManifestDoneQuery = sqlext.SimplifyWhitespace(`
	UPDATE repos SET next_manifest_sync_at = $2 WHERE id = $1
`)

var syncManifestCleanupEmptyQuery = sqlext.SimplifyWhitespace(`
	DELETE FROM repos r WHERE id = $1 AND (SELECT COUNT(*) FROM manifests WHERE repo_id = r.id) = 0
`)

// ManifestSyncJob is a jobloop.Job. Each task finds a repository in a replica account where
// manifests have not been synced for more than an hour, and syncs its manifests.
// Syncing involves replicating tag changes, manifest deletions, and new referrers
// of manifests already present in the replica.
func (j *Janitor) ManifestSyncJob(registerer prometheus.Registerer) jobloop.Job { //nolint:dupl // false positive
	return (&jobloop.ProducerConsumerJob[models.Repository]{
		Metadata: jobloop.JobMetadata{
			ReadableName: "manifest sync in replica repos",
			CounterOpts: prometheus.CounterOpts{
				Name: "keppel_manifest_syncs",
				Help: "Counter for manifest syncs in replica repos.",
			},
		},
		DiscoverTask: func(ctx context.Context, _ prometheus.Labels) (models.Repository, error) {
			return models.RepositoryStore.SelectOne(ctx, j.db, syncManifestRepoSelectQuery, j.timeNow())
		},
		ProcessTask: j.syncManifestsInReplicaRepo,
	}).Setup(registerer)
}

func (j *Janitor) syncManifestsInReplicaRepo(ctx context.Context, repo models.Repository, _ prometheus.Labels) (returnedError error) {
	defer func() {
		timeUntilNextSync := 1 * time.Hour
		if returnedError != nil {
			timeUntilNextSync = 5 * time.Minute
		}
		_, err := gsql.Exec(ctx, j.db, syncManifestDoneQuery, repo.ID, j.timeNow().Add(j.addJitter(timeUntilNextSync)))
		if err != nil {
			if returnedError == nil {
				returnedError = fmt.Errorf("could not update next_manifest_sync_at: %w", err)
			} else {
				returnedError = fmt.Errorf("%w (additional error while trying to update next_manifest_sync_at: %s)", returnedError, err.Error())
			}
		}
	}()

	// find corresponding account
	account, err := keppel.FindAccount(ctx, j.db, repo.AccountName)
	if err != nil {
		return fmt.Errorf("cannot find account for repo %s: %w", repo.FullName(), err)
	}

	tagPolicies, err := keppel.ParseTagPolicies(account.TagPoliciesJSON)
	if err != nil {
		return err
	}

	// do not perform manifest sync while account is in deletion (deletion mode blocks all kinds of replication)
	if !account.IsDeleting {
		syncPayload, err := j.getReplicaSyncPayload(ctx, account, repo)
		if err != nil {
			return err
		}
		discovered := make(map[digest.Digest]bool)
		err = j.performTagSync(ctx, account.Reduced(), repo, tagPolicies, syncPayload, discovered)
		if err != nil {
			return fmt.Errorf("while syncing tags in repo %s: %w", repo.FullName(), err)
		}
		err = j.performManifestSync(ctx, account.Reduced(), repo, tagPolicies, syncPayload)
		if err != nil {
			return fmt.Errorf("while syncing manifests in repo %s: %w", repo.FullName(), err)
		}
		// Sync referrers for all remaining manifests, including those with unchanged tags.
		manifests, err := models.ManifestStore.SelectWhere(ctx, j.db, `repo_id = $1`, repo.ID).Collect()
		if err != nil {
			return fmt.Errorf("cannot list manifests in repo %s: %w", repo.FullName(), err)
		}

		p := j.processor()
		var referrers map[digest.Digest][]digest.Digest
		if syncPayload != nil {
			referrers = syncPayload.Referrers
			localDigests := make(map[digest.Digest]bool, len(manifests))
			for _, manifest := range manifests {
				localDigests[manifest.Digest] = true
			}
			for subject, digests := range referrers {
				referrers[subject] = slices.DeleteFunc(digests, func(d digest.Digest) bool {
					return localDigests[d]
				})
			}
		}
		var errs errext.ErrorSet
		for _, manifest := range manifests {
			err := p.ReplicateReferrers(ctx, account.Reduced(), repo.Reduced(), manifest.Digest, tagPolicies, referrers, discovered, keppel.AuditContext{
				UserIdentity: janitorUserIdentity{TaskName: "manifest-sync"},
				Request:      janitorDummyRequest,
			})
			if err != nil {
				errs.Add(fmt.Errorf("while syncing referrers of manifest %s in repo %s: %w", manifest.Digest, repo.FullName(), err))
			}
		}
		if !errs.IsEmpty() {
			return errors.New(errs.Join(", "))
		}
	}

	_, err = gsql.Exec(ctx, j.db, syncManifestCleanupEmptyQuery, repo.ID)
	return err
}

// When performing a manifest/tag sync, and the upstream is one of our peers,
// we can use the replica-sync API instead of polling each manifest and tag
// individually. This also synchronizes our own last_pulled_at timestamps into
// the primary account. The primary therefore gains a complete picture of pull
// activity, which is required for some GC policies to work correctly.
func (j *Janitor) getReplicaSyncPayload(ctx context.Context, account models.Account, repo models.Repository) (*keppel.ReplicaSyncPayload, error) {
	// the replica-sync API is only available when upstream is a peer
	if account.UpstreamPeerHostName == "" {
		return nil, nil
	}

	// get peer
	peer, err := keppel.FindPeer(ctx, j.db, account.UpstreamPeerHostName)
	if err != nil {
		return nil, err
	}

	// get token for peer
	client, err := peerclient.New(ctx, j.cfg, peer, auth.PeerAPIScope)
	if err != nil {
		return nil, err
	}

	// assemble request body
	tagsByDigest := make(map[digest.Digest][]keppel.TagForSync)
	query := `SELECT name, digest, last_pulled_at FROM tags WHERE repo_id = $1`
	err = sqlext.ForeachRow(j.db, query, []any{repo.ID}, func(rows *sql.Rows) error {
		var (
			name         string
			digest       digest.Digest
			lastPulledAt Option[time.Time]
		)
		err = rows.Scan(&name, &digest, &lastPulledAt)
		if err != nil {
			return err
		}
		tagsByDigest[digest] = append(tagsByDigest[digest], keppel.TagForSync{
			Name:         name,
			LastPulledAt: keppel.MaybeTimeToUnix(lastPulledAt),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	var manifests []keppel.ManifestForSync
	query = `SELECT digest, last_pulled_at FROM manifests WHERE repo_id = $1`
	err = sqlext.ForeachRow(j.db, query, []any{repo.ID}, func(rows *sql.Rows) error {
		var (
			digest       digest.Digest
			lastPulledAt Option[time.Time]
		)
		err = rows.Scan(&digest, &lastPulledAt)
		if err != nil {
			return err
		}
		manifests = append(manifests, keppel.ManifestForSync{
			Digest:       digest,
			LastPulledAt: keppel.MaybeTimeToUnix(lastPulledAt),
			Tags:         tagsByDigest[digest],
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	return client.PerformReplicaSync(ctx, repo.FullName(), keppel.ReplicaSyncPayload{Manifests: manifests})
}

func (j *Janitor) performTagSync(ctx context.Context, account models.ReducedAccount, repo models.Repository, tagPolicies []keppel.TagPolicy, syncPayload *keppel.ReplicaSyncPayload, discovered map[digest.Digest]bool) error {
	tags, err := models.TagStore.SelectWhere(ctx, j.db, `repo_id = $1`, repo.ID).Collect()
	if err != nil {
		return fmt.Errorf("cannot list tags: %w", err)
	}

	p := j.processor()
	var referrers map[digest.Digest][]digest.Digest
	if syncPayload != nil {
		referrers = syncPayload.Referrers
	}
TAG:
	for _, tag := range tags {
		// if we have a ReplicaSyncPayload available, use it
		if syncPayload != nil {
			switch syncPayload.DigestForTag(tag.Name) {
			case tag.Digest:
				// the tag still points to the same digest - nothing to do
				continue TAG
			case "":
				// the tag was deleted - replicate the tag deletion into our replica
				err := models.TagStore.Delete(ctx, j.db, tag)
				if err != nil {
					return err
				}
				continue TAG
			default:
				// the tag was updated to point to a different manifest - replicate it
				// using the generic codepath below
				break
			}
		}

		// we want to check if upstream still has the tag, and if it has moved to a
		// different manifest, replicate that manifest; all of that boils down to
		// just a ReplicateManifestAndReferrers() call
		ref := models.ManifestReference{Tag: tag.Name}
		_, _, err := p.ReplicateManifestAndReferrers(ctx, account, repo.Reduced(), ref, tagPolicies, referrers, discovered, keppel.AuditContext{
			UserIdentity: janitorUserIdentity{TaskName: "tag-sync"},
			Request:      janitorDummyRequest,
		})
		if err != nil {
			// if the tag itself (and only the tag itself!) 404s, we can replicate the tag deletion into our replica
			err404, ok := errext.As[processor.UpstreamManifestMissingError](err)
			if ok && err404.Ref == ref {
				err := models.TagStore.Delete(ctx, j.db, tag)
				if err != nil {
					return err
				}
			} else {
				// all other errors fail the sync
				return fmt.Errorf("while syncing tag %s: %w", tag.Name, err)
			}
		}
	}

	return nil
}

var repoUntaggedManifestsSelectQuery = models.ManifestStore.MustPrepareSelectQueryWhere(
	`repo_id = $1 AND digest NOT IN (SELECT DISTINCT digest FROM tags WHERE repo_id = $1)`,
)

func (j *Janitor) performManifestSync(ctx context.Context, account models.ReducedAccount, repo models.Repository, tagPolicies []keppel.TagPolicy, syncPayload *keppel.ReplicaSyncPayload) error {
	// enumerate manifests in this repo (this only needs to consider untagged
	// manifests: we run right after performTagSync, therefore all images that are
	// tagged right now were already confirmed to still be good)
	manifests, err := repoUntaggedManifestsSelectQuery.Select(ctx, j.db, repo.ID).Collect()
	if err != nil {
		return fmt.Errorf("cannot list manifests: %w", err)
	}

	// check which manifests need to be deleted
	shallDeleteManifest := make(map[digest.Digest]bool)
	p := j.processor()
	for _, manifest := range manifests {
		// if we have a ReplicaSyncPayload available, use it to check manifest existence
		if syncPayload != nil {
			if !syncPayload.HasManifest(manifest.Digest) {
				shallDeleteManifest[manifest.Digest] = true
			}
			continue
		}

		// when querying an external registry, we have to check each manifest one-by-one
		ref := models.ManifestReference{Digest: manifest.Digest}
		exists, err := p.CheckManifestOnPrimary(ctx, account, repo.Reduced(), ref)
		if err != nil {
			return fmt.Errorf("cannot check existence of manifest %s on primary account: %w", manifest.Digest, err)
		}
		if !exists {
			shallDeleteManifest[manifest.Digest] = true
		}
	}

	// if nothing needs to be deleted, we're done here
	if len(shallDeleteManifest) == 0 {
		return nil
	}

	// enumerate manifest-manifest refs in this repo
	parentDigestsOf := make(map[digest.Digest][]digest.Digest)
	err = sqlext.ForeachRow(j.db, syncManifestEnumerateRefsQuery, []any{repo.ID}, func(rows *sql.Rows) error {
		var (
			parentDigest digest.Digest
			childDigest  digest.Digest
		)
		err = rows.Scan(&parentDigest, &childDigest)
		if err != nil {
			return err
		}
		parentDigestsOf[childDigest] = append(parentDigestsOf[childDigest], parentDigest)
		return nil
	})
	if err != nil {
		return fmt.Errorf("cannot enumerate manifest-manifest refs: %w", err)
	}

	// delete manifests in correct order (if there is a parent-child relationship,
	// we always need to delete the parent manifest first, otherwise the database
	// will complain because of its consistency checks)
	if len(shallDeleteManifest) > 0 {
		logg.Info("deleting %d manifests in repo %s that were deleted on corresponding primary account", len(shallDeleteManifest), repo.FullName())
	}
	manifestWasDeleted := make(map[digest.Digest]bool)
	for len(shallDeleteManifest) > 0 {
		deletedSomething := false
	MANIFEST:
		for digestToBeDeleted := range shallDeleteManifest {
			if slices.ContainsFunc(parentDigestsOf[digestToBeDeleted], func(parentDigest digest.Digest) bool { return !manifestWasDeleted[parentDigest] }) {
				// cannot delete this manifest yet because it's still being referenced - retry in next iteration
				continue MANIFEST
			}

			// no manifests left that reference this one - we can delete it
			err := j.processor().DeleteManifest(ctx, account, repo.Reduced(), digestToBeDeleted, tagPolicies, keppel.AuditContext{
				UserIdentity: janitorUserIdentity{TaskName: "manifest-sync"},
				Request:      janitorDummyRequest,
			})
			if err != nil {
				return fmt.Errorf("cannot remove deleted manifest %s: %w", digestToBeDeleted, err)
			}

			// remove deletion from work queue (so that we can eventually exit from the outermost loop)
			delete(shallDeleteManifest, digestToBeDeleted)

			// track deletion (so that we can eventually start deleting manifests referenced by this one)
			manifestWasDeleted[digestToBeDeleted] = true

			// track that we're making progress
			deletedSomething = true
		}

		// we should be deleting something in each iteration, otherwise we will get stuck in an infinite loop
		if !deletedSomething {
			return fmt.Errorf("cannot remove deleted manifests %v because they are still being referenced by other manifests (this smells like an inconsistency on the primary account)",
				slices.Collect(maps.Keys(shallDeleteManifest)))
		}
	}

	return nil
}

var vulnCheckBlobSelectQuery = sqlext.SimplifyWhitespace(`
	SELECT b.* FROM blobs b
	JOIN manifest_blob_refs r ON b.id = r.blob_id
		WHERE r.repo_id = $1 AND r.digest = $2
`)

func (j *Janitor) collectManifestLayerBlobs(ctx context.Context, manifest models.Manifest, parsedManifest keppel.ParsedManifest) (layerBlobs []models.Blob, err error) {
	blobs, err := models.BlobStore.Select(ctx, j.db, vulnCheckBlobSelectQuery, manifest.RepositoryID, manifest.Digest).Collect()
	if err != nil {
		return nil, err
	}

	isLayer := make(map[digest.Digest]bool)
	for _, desc := range parsedManifest.FindImageLayerBlobs() {
		isLayer[desc.Digest] = true
	}

	for _, blob := range blobs {
		if isLayer[blob.Digest] {
			layerBlobs = append(layerBlobs, blob)
		}
	}

	return layerBlobs, nil
}

const (
	trivySecurityInfoBatchSize = 50
	trivySecurityInfoThreads   = 10
)

var securityCheckSelectQuery = sqlext.SimplifyWhitespace(fmt.Sprintf(`
	SELECT * FROM trivy_security_info
	WHERE next_check_at <= $1 AND repo_id NOT IN (
		SELECT r.id FROM repos r
		JOIN accounts a ON r.account_name = a.name
		WHERE a.is_deleting
	)
	-- manifests without any check first, then sorted by schedule, then sorted by digest for deterministic behavior in unit test
	ORDER BY next_check_at IS NULL DESC, next_check_at ASC, digest ASC
	-- only one manifests at a time
	LIMIT %d
	-- prevent other job loops from working on the same asset concurrently
	FOR UPDATE SKIP LOCKED
`, trivySecurityInfoBatchSize))

// CheckTrivySecurityStatusJob is a joploop.Job. Each task takes a batch of trivy security scanning info
// from the database and processes it.
func (j *Janitor) CheckTrivySecurityStatusJob(registerer prometheus.Registerer) jobloop.Job {
	return (&jobloop.TxGuardedJob[*gsql.Tx, []models.TrivySecurityInfo]{
		Metadata: jobloop.JobMetadata{
			ReadableName:    "check trivy security status",
			ConcurrencySafe: true,
			CounterOpts: prometheus.CounterOpts{
				Name: "keppel_trivy_security_status_checks",
				Help: "Counter for Trivy security checks runs in manifests.",
			},
		},
		BeginTx: j.db.Begin,
		DiscoverRow: func(ctx context.Context, tx *gsql.Tx, _ prometheus.Labels) ([]models.TrivySecurityInfo, error) {
			securityInfos, err := models.TrivySecurityInfoStore.Select(ctx, tx, securityCheckSelectQuery, j.timeNow()).Collect()

			// jobloop expects to receive errNoRows instead of an empty result
			if len(securityInfos) == 0 {
				err = sql.ErrNoRows
			}

			return securityInfos, err
		},
		ProcessRow: j.processTrivySecurityInfo,
	}).Setup(registerer)
}

// processTrivySecurityInfo parallelises the CheckTrivySecurityStatusJob jobloop without requiring extra database connections.
// It processes SecurityInfos in batches maximum the size of trivySecurityInfoBatchSize and runs the value of trivySecurityInfoThreads in parallel.
func (j *Janitor) processTrivySecurityInfo(ctx context.Context, tx *gsql.Tx, securityInfos []models.TrivySecurityInfo, labels prometheus.Labels) error {
	// prevent deadlocks by waiting for more securityInfos in range below
	batchSize := trivySecurityInfoBatchSize
	lenSecurityInfo := len(securityInfos)
	if batchSize < lenSecurityInfo {
		batchSize = lenSecurityInfo
	}

	inputChan := make(chan models.TrivySecurityInfo, batchSize)
	for _, securityInfo := range securityInfos {
		inputChan <- securityInfo
	}
	close(inputChan)

	threads := min(trivySecurityInfoThreads, lenSecurityInfo)

	type chanReturnStruct struct {
		securityInfo models.TrivySecurityInfo
		err          error
	}

	// create a channel the size of the threads we are going to spawn to not deadlock when ranging over it
	returnChan := make(chan chanReturnStruct, threads)
	// The WaitGroup keeps track of the opened go routines and makes sure the returnChan is closed when all started go routines exited.
	var wg sync.WaitGroup

	for range threads {
		wg.Go(func() {
			// inputChan acts as a queue here and each go routine picks the next SecurityInfo task when it is done with the previous
			for securityInfo := range inputChan {
				err := j.doSecurityCheck(ctx, &securityInfo)
				returnChan <- chanReturnStruct{
					securityInfo: securityInfo,
					err:          err,
				}
			}
		})
	}

	// make sure the below range over the returnChan is not blocking forever
	go func() {
		wg.Wait()
		close(returnChan)
	}()

	var errs errext.ErrorSet
	for returned := range returnChan {
		if returned.err != nil {
			errs.Add(returned.err)
		}
		errs.Add(models.TrivySecurityInfoStore.Update(ctx, tx, returned.securityInfo))
	}

	errs.Add(tx.Commit())

	if !errs.IsEmpty() {
		return errors.New(errs.Join(", "))
	}

	return nil
}

// NOTE: The `repo_id` match in the various JOIN and WHERE clauses is technically a bit redundant,
// but having this allows us to use foreign-key indices for all joins to get a nice performance boost.
var securityInfoCheckSubmanifestInfoQuery = sqlext.SimplifyWhitespace(`
	SELECT t.vuln_status FROM manifests m
	JOIN manifest_manifest_refs r ON m.repo_id = r.repo_id AND m.digest = r.child_digest
	JOIN trivy_security_info t ON m.repo_id = t.repo_id AND m.digest = t.digest
		WHERE r.repo_id = $1 AND r.parent_digest = $2
`)

var trivyTransientErrorsRxs = []*regexp.Regexp{
	regexp.MustCompile(`connect: connection refused$`),
	regexp.MustCompile(`i/o timeout$`),
	regexp.MustCompile(`unexpected status code 502 Bad Gateway$`),
	regexp.MustCompile(`unexpected status code 503 Service Unavailable$`),
}

func isTrivyTransientError(msg string) bool {
	for _, rx := range trivyTransientErrorsRxs {
		if rx.MatchString(msg) {
			return true
		}
	}
	return false
}

var enrichReportSemaphore = syncext.NewSemaphore(3)

func (j *Janitor) doSecurityCheck(ctx context.Context, securityInfo *models.TrivySecurityInfo) (returnedError error) {
	// load corresponding repo, account and manifest
	repo, err := keppel.FindRepositoryByID(ctx, j.db, securityInfo.RepositoryID)
	if err != nil {
		return fmt.Errorf("cannot find repo for manifest %s: %w", securityInfo.Digest, err)
	}
	account, err := keppel.FindAccount(ctx, j.db, repo.AccountName)
	if err != nil {
		return fmt.Errorf("cannot find account for repo %s: %w", repo.FullName(), err)
	}

	// clear timing information (this will be filled down below once we actually talk to Trivy;
	// if any preflight check fails, the fields stay at None)
	securityInfo.CheckedAt = None[time.Time]()
	securityInfo.CheckDurationSecs = None[float64]()

	// skip validation while account is being deleted (an ongoing deletion blocks
	// all kinds of activity on an account's contents)
	if account.IsDeleting {
		securityInfo.NextCheckAt = Some(j.timeNow().Add(j.addJitter(1 * time.Hour)))
		return nil
	}

	manifest, err := keppel.FindManifest(ctx, j.db, repo.Reduced(), securityInfo.Digest)
	if err != nil {
		return fmt.Errorf("cannot find manifest for repo %s and digest %s: %w", repo.FullName(), securityInfo.Digest, err)
	}
	manifestBytes, err := j.sd.ReadManifest(ctx, account.Reduced(), repo.Name, manifest.Digest)
	if err != nil {
		return err
	}
	parsedManifest, err := keppel.ParseManifest(manifest.MediaType, manifestBytes)
	if err != nil {
		return err
	}
	manifestDigest := digest.FromBytes(manifestBytes)
	if manifest.Digest != "" && manifestDigest != manifest.Digest {
		return keppel.ErrDigestInvalid.With("actual manifest digest is %s", manifestDigest)
	}

	continueCheck, layerBlobs, err := j.checkPreConditionsForTrivy(ctx, account.Reduced(), repo, manifest, parsedManifest, securityInfo)
	if err != nil {
		securityInfo.VulnerabilityStatus = models.ErrorVulnerabilityStatus
		securityInfo.Message = err.Error()
		securityInfo.NextCheckAt = Some(j.timeNow().Add(j.addJitter(trivyRecheckErrorManifestInterval)))
		return err
	}
	if !continueCheck {
		return nil
	}

	relevantPolicies, err := keppel.GetSecurityScanPolicies(account, repo)
	if err != nil {
		return err
	}

	// we know that this image will not be "Unsupported", so the rest is the part where we actually
	// talk to Trivy (well, mostly anyway), so that part deserves to be measured for performance
	checkStartedAt := j.timeNow()
	defer func() {
		if returnedError == nil {
			checkFinishedAt := j.timeNow()
			securityInfo.CheckedAt = Some(checkFinishedAt)
			securityInfo.CheckDurationSecs = Some(checkFinishedAt.Sub(checkStartedAt).Seconds())
			return
		}

		// retry in a bit again but only write down the error if it is not transient
		securityInfo.NextCheckAt = Some(j.timeNow().Add(j.addJitter(trivyRecheckErrorManifestInterval)))

		if !isTrivyTransientError(returnedError.Error()) {
			securityInfo.Message = returnedError.Error()
			securityInfo.VulnerabilityStatus = models.ErrorVulnerabilityStatus
		}

		returnedError = fmt.Errorf("cannot check manifest %s@%s: %w", repo.FullName(), securityInfo.Digest, returnedError)
	}()

	imageRef := models.ImageReference{
		Host:      j.cfg.APIPublicHostname,
		RepoName:  fmt.Sprintf("%s/%s", account.Name, repo.Name),
		Reference: models.ManifestReference{Digest: manifest.Digest},
	}

	tokenResp, err := auth.IssueTokenForTrivy(j.cfg, repo.FullName())
	if err != nil {
		return err
	}

	// ask Trivy for the security status of the manifest
	securityInfo.Message = "" // unless it gets set to something else below

	// Trivy has an internal timeout we set to 10m per image (which is already an
	// insanely generous timeout) and we give it a bit of headroom to start
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute+30*time.Second)
	defer cancel()

	var securityStatuses []models.VulnerabilityStatus

	if len(layerBlobs) > 0 {
		payload, err := j.cfg.Trivy.ScanManifest(ctx, tokenResp.Token, imageRef, "json")
		if err != nil {
			return fmt.Errorf("scan error: %w", err)
		}
		defer payload.Contents.Close()

		// Enriching a report is very expensive in terms of memory footprint, since we need to deserialize the entire report into RAM,
		// and then render the enriched payload into a buffer.
		//
		// To avoid spiky memory usage and/or oomkills, we only allow a small number of report enrichments to be in flight at any time.
		// This is not a major limit on the overall concurrency of Trivy report collection, since the majority of time is spent
		// outside of this critical region in ScanManifest() above (waiting for the Trivy server to start sending us a report).
		err = enrichReportSemaphore.RunFallible(func() error {
			status, err := relevantPolicies.EnrichReport(&payload, j.timeNow())
			if err != nil {
				return fmt.Errorf("could not process report: %w", err)
			}
			securityStatuses = append(securityStatuses, status)

			// abort if the account is in deletion mode in the meantime
			accountIsInDeleting, err := oblast.SelectOne[bool](ctx, j.db, `SELECT is_deleting FROM accounts WHERE name = $1`, account.Name)
			if err != nil {
				return fmt.Errorf("could not check if account %s is in deletion mode: %w", account.Name, err)
			}
			if accountIsInDeleting {
				return fmt.Errorf("account %s is in deletion mode, skip storing Trivy report", account.Name)
			}

			err = j.sd.WriteTrivyReport(ctx, account.Reduced(), repo.Name, securityInfo.Digest, payload)
			if err != nil {
				return fmt.Errorf("could not store report: %w", err)
			}
			securityInfo.HasEnrichedReport = true
			return nil
		})
		if err != nil {
			return err
		}
	}

	// could the image have constituent images?
	if manifest.MediaType != imageManifest.DockerV2Schema2MediaType && manifest.MediaType != imagespecs.MediaTypeImageManifest {
		// collect vulnerability status of constituent images
		substatuses, err := oblast.Select[models.VulnerabilityStatus](ctx, j.db, securityInfoCheckSubmanifestInfoQuery, repo.ID, manifest.Digest).Collect()
		if err != nil {
			return err
		}
		securityStatuses = append(securityStatuses, substatuses...)
	}

	newVulnerabilityStatus := models.MergeVulnerabilityStatuses(securityStatuses...)

	// Reset VulnerabilityStatusChangedAt if the new status is a "pseudo" value
	if newVulnerabilityStatus.HasReport() {
		// The vulnerability status of the manifest counts as changed if it was previously not a pseudo-value
		// (aka it had a report) and the new status is different from the old one.
		if securityInfo.VulnerabilityStatus.HasReport() && securityInfo.VulnerabilityStatus != newVulnerabilityStatus {
			securityInfo.VulnerabilityStatusChangedAt = Some(j.timeNow())
		}
	} else {
		securityInfo.VulnerabilityStatusChangedAt = None[time.Time]()
	}

	securityInfo.VulnerabilityStatus = newVulnerabilityStatus

	// Do not re-check new vulnerability reports which are EOSL
	// Also see EnrichReport which clears the report's Results
	if newVulnerabilityStatus == models.RottenVulnerabilityStatus {
		securityInfo.NextCheckAt = None[time.Time]()
	} else {
		// regular recheck loop (vulnerability status might change if Trivy adds new vulnerabilities to its DB)
		securityInfo.NextCheckAt = Some(j.timeNow().Add(j.addJitter(1 * time.Hour)))
	}

	return nil
}

var blobUncompressedSizeTooBigGiB float64 = 10

const (
	trivyRecheckUnsupportedManifestInterval = 24 * time.Hour
	trivyRecheckErrorManifestInterval       = 5 * time.Minute
)

func (j *Janitor) checkPreConditionsForTrivy(ctx context.Context, account models.ReducedAccount, repo models.Repository, manifest models.Manifest, parsedManifest keppel.ParsedManifest, securityInfo *models.TrivySecurityInfo) (continueCheck bool, layerBlobs []models.Blob, err error) {
	layerBlobs, err = j.collectManifestLayerBlobs(ctx, manifest, parsedManifest)
	if err != nil {
		return false, nil, err
	}

	// Skip unsupported oci manifests like ORAS images have application-specific MediaTypes that we do not know how to
	// inspect (e.g. `application/vnd.aquasec.trivy.config.v1+json` for Trivy vulnerability DBs) or buildkit cache "application/vnd.buildkit.cacheconfig.v0"
	if blobInfo := parsedManifest.FindImageConfigBlob(); blobInfo == nil && manifest.MediaType != imagespecs.MediaTypeImageIndex && manifest.MediaType != imageManifest.DockerV2ListMediaType ||
		blobInfo != nil && blobInfo.MediaType != imagespecs.MediaTypeImageConfig && blobInfo.MediaType != imageManifest.DockerV2Schema2ConfigMediaType {
		securityInfo.VulnerabilityStatus = models.UnsupportedVulnerabilityStatus
		if blobInfo == nil {
			securityInfo.Message = fmt.Sprintf("vulnerability scanning is not supported for manifests with media type %q because no supported config blob is present", manifest.MediaType)
		} else {
			securityInfo.Message = fmt.Sprintf("vulnerability scanning is not supported for manifests with config media type %q", blobInfo.MediaType)
		}
		securityInfo.NextCheckAt = Some(j.timeNow().Add(j.addJitter(trivyRecheckUnsupportedManifestInterval)))
		return false, layerBlobs, nil
	}

	// filter media types that trivy is known to support
	for _, blob := range layerBlobs {
		if blob.Compression() == models.BlobCompressionUnknown {
			securityInfo.VulnerabilityStatus = models.UnsupportedVulnerabilityStatus
			securityInfo.Message = fmt.Sprintf("vulnerability scanning is not supported for blob layers with media type %q", blob.MediaType)
			securityInfo.NextCheckAt = Some(j.timeNow().Add(j.addJitter(trivyRecheckUnsupportedManifestInterval)))
			return false, layerBlobs, nil
		}
	}

	// can only validate when all blobs are present in the storage
	for _, blob := range layerBlobs {
		if blob.StorageID == "" {
			// if the manifest is fairly new, the user who replicated it is probably
			// still replicating it; give them 10 minutes to finish replicating it
			securityInfo.NextCheckAt = Some(manifest.PushedAt.Add(j.addJitter(10 * time.Minute)))
			if nextCheckAt, ok := securityInfo.NextCheckAt.Unpack(); ok && nextCheckAt.After(j.timeNow()) {
				return false, layerBlobs, nil
			}
			// otherwise we do the replication ourselves
			_, err := j.processor().ReplicateBlob(ctx, blob, account, repo.Reduced(), nil)
			if err != nil {
				return false, layerBlobs, err
			}
			// after successful replication, restart this call to read the new blob with the correct StorageID from the DB
			return j.checkPreConditionsForTrivy(ctx, account, repo, manifest, parsedManifest, securityInfo)
		}

		if blob.BlocksVulnScanning.IsNone() {
			compression := blob.Compression()

			// when measuring uncompressed size, use LimitReader as a simple but
			// effective guard against zip bombs
			limitBytes := int64(1 << 30 * blobUncompressedSizeTooBigGiB)
			var numberBytes int64

			if compression == models.BlobCompressionNone {
				if blob.SizeBytes > math.MaxInt64 {
					numberBytes = math.MaxInt64
				} else {
					numberBytes = int64(blob.SizeBytes)
				}
			} else {
				// uncompress the blob to check if it's too large for Trivy to handle within its allotted timeout
				reader, err := j.sd.ReadBlob(ctx, account, blob.StorageID)
				if err != nil {
					return false, layerBlobs, fmt.Errorf("cannot read blob %s: %w", blob.Digest, err)
				}
				defer reader.Close()

				compressedReader, err := compression.Reader(reader)
				if err != nil {
					if errors.Is(err, gzip.ErrHeader) || errors.Is(err, zstd.ErrMagicMismatch) {
						logg.Info("marking blob %s as blocking vulnerability scanning: cannot create %s reader: %s", blob.Digest, compression, err.Error())
						blob.BlocksVulnScanning = Some(models.BlobVulnScanningBlockedByDecompressError)
					} else {
						return false, layerBlobs, fmt.Errorf("cannot create %s reader for blob %s: %w", compression, blob.Digest, err)
					}
				} else {
					defer compressedReader.Close()

					numberBytes, err = io.Copy(io.Discard, io.LimitReader(compressedReader, limitBytes+1))
					if err != nil {
						if errors.Is(err, zstd.ErrMagicMismatch) {
							logg.Info("marking blob %s as blocking vulnerability scanning: cannot decompress %s blob: %s", blob.Digest, compression, err.Error())
							blob.BlocksVulnScanning = Some(models.BlobVulnScanningBlockedByDecompressError)
						} else {
							return false, layerBlobs, fmt.Errorf("cannot decompress %s blob %s: %w", compression, blob.Digest, err)
						}
					}
				}
			}

			// If we could successfully count the bytes and at least one layer/blob is at least the limit, mark it as blocking vulnerability scanning
			if blob.BlocksVulnScanning.IsNone() {
				if numberBytes >= limitBytes {
					blob.BlocksVulnScanning = Some(models.BlobVulnScanningBlockedBySize)
				} else {
					blob.BlocksVulnScanning = Some(models.BlobVulnScanningNotBlocked)
				}
			}
			_, err = gsql.Exec(ctx, j.db, `UPDATE blobs SET blocks_vuln_scanning = $1 WHERE id = $2`, blob.BlocksVulnScanning, blob.ID)
			if err != nil {
				return false, layerBlobs, err
			}
		}

		if reason, ok := blob.BlocksVulnScanning.Unpack(); ok && reason.Blocks() {
			securityInfo.VulnerabilityStatus = models.UnsupportedVulnerabilityStatus
			switch reason {
			case models.BlobVulnScanningBlockedBySize:
				securityInfo.Message = fmt.Sprintf("vulnerability scanning is not supported for uncompressed image layers above %g GiB", blobUncompressedSizeTooBigGiB)
			case models.BlobVulnScanningBlockedByDecompressError:
				securityInfo.Message = "vulnerability scanning is not supported because an image layer could not be decompressed"
			default:
				securityInfo.Message = fmt.Sprintf("vulnerability scanning is not supported (reason: %q)", reason)
			}
			securityInfo.NextCheckAt = Some(j.timeNow().Add(j.addJitter(trivyRecheckUnsupportedManifestInterval)))
			return false, layerBlobs, nil
		}
	}

	return true, layerBlobs, nil
}
