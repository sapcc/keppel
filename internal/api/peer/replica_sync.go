// SPDX-FileCopyrightText: 2021 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package peerv1

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/sapcc/go-bits/httpapi"
	"github.com/sapcc/go-bits/respondwith"
	"github.com/sapcc/go-bits/sqlext"
	"go.xyrillian.de/gg/pathrouter"

	"github.com/sapcc/keppel/internal/keppel"
	"github.com/sapcc/keppel/internal/models"
)

// Implementation for the POST /peer/v1/sync-replica/:account/:repo endpoint.
func (a *API) handleSyncReplica(w http.ResponseWriter, r *http.Request) {
	httpapi.IdentifyEndpoint(r, "/peer/v1/sync-replica/:account/:repo")
	ctx := r.Context()
	peer := a.authenticateRequest(ctx, w, r)
	if peer == nil {
		return
	}

	// decode request body
	var req keppel.ReplicaSyncPayload
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&req)
	if err != nil {
		http.Error(w, "request body is not valid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	// find account
	accountName := models.AccountName(pathrouter.VariableValue(r, "account"))
	accountExists, err := keppel.DoesAccountExist(ctx, a.db, accountName)
	if respondwith.ObfuscatedErrorText(w, err) {
		return
	}
	if !accountExists {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}

	// find repository
	repo, err := keppel.FindReducedRepository(ctx, a.db, pathrouter.VariableValue(r, "repo"), accountName)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "repository not found", http.StatusNotFound)
		return
	}
	if respondwith.ObfuscatedErrorText(w, err) {
		return
	}

	// if we don't have any last_pulled_at values in the request, we can skip
	// preparing the respective UPDATE statements below
	hasManifestsLastPulledAt := false
	hasTagsLastPulledAt := false
	for _, m := range req.Manifests {
		if m.LastPulledAt.IsSome() {
			hasManifestsLastPulledAt = true
		}
		for _, t := range m.Tags {
			if t.LastPulledAt.IsSome() {
				hasTagsLastPulledAt = true
			}
		}
	}

	// update our own last_pulled_at timestamps to cover pulls performed on the replica side
	query := `UPDATE manifests SET last_pulled_at = $3 WHERE repo_id = $1 AND digest = $2 AND (last_pulled_at IS NULL OR last_pulled_at < $3)`
	if hasManifestsLastPulledAt {
		err = sqlext.WithPreparedStatement(a.db, query, func(stmt *sql.Stmt) error {
			for _, m := range req.Manifests {
				lastPulledAt, ok := m.LastPulledAt.Unpack()
				if !ok {
					continue
				}
				_, err := stmt.Exec(repo.ID, m.Digest, time.Unix(lastPulledAt, 0))
				if err != nil {
					return err
				}
			}
			return nil
		})
		if respondwith.ObfuscatedErrorText(w, err) {
			return
		}
	}

	query = `UPDATE tags SET last_pulled_at = $4 WHERE repo_id = $1 AND digest = $2 AND name = $3 AND (last_pulled_at IS NULL OR last_pulled_at < $4)`
	if hasTagsLastPulledAt {
		err = sqlext.WithPreparedStatement(a.db, query, func(stmt *sql.Stmt) error {
			for _, m := range req.Manifests {
				for _, t := range m.Tags {
					lastPulledAt, ok := t.LastPulledAt.Unpack()
					if !ok {
						continue
					}
					_, err := stmt.Exec(repo.ID, m.Digest, t.Name, time.Unix(lastPulledAt, 0))
					if err != nil {
						return err
					}
				}
			}
			return nil
		})
		if respondwith.ObfuscatedErrorText(w, err) {
			return
		}
	}

	// gather the data for our side of the bargain
	tagsByDigest := make(map[digest.Digest][]keppel.TagForSync)
	query = `SELECT name, digest FROM tags WHERE repo_id = $1`
	err = sqlext.ForeachRow(a.db, query, []any{repo.ID}, func(rows *sql.Rows) error {
		var (
			name   string
			digest digest.Digest
		)
		err = rows.Scan(&name, &digest)
		if err != nil {
			return err
		}
		tagsByDigest[digest] = append(tagsByDigest[digest], keppel.TagForSync{Name: name})
		return nil
	})
	if respondwith.ObfuscatedErrorText(w, err) {
		return
	}

	var manifests []keppel.ManifestForSync
	referrers := make(map[digest.Digest][]digest.Digest)
	query = `SELECT digest, subject_digest FROM manifests WHERE repo_id = $1`
	err = sqlext.ForeachRow(a.db, query, []any{repo.ID}, func(rows *sql.Rows) error {
		var manifestDigest, subjectDigest digest.Digest
		err = rows.Scan(&manifestDigest, &subjectDigest)
		if err != nil {
			return err
		}
		manifests = append(manifests, keppel.ManifestForSync{
			Digest: manifestDigest,
			Tags:   tagsByDigest[manifestDigest],
		})
		if subjectDigest != "" {
			referrers[subjectDigest] = append(referrers[subjectDigest], manifestDigest)
		}
		return nil
	})
	if respondwith.ObfuscatedErrorText(w, err) {
		return
	}

	respondwith.JSON(w, http.StatusOK, keppel.ReplicaSyncPayload{Manifests: manifests, Referrers: referrers})
}
