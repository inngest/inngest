package apiv1

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/publicerr"
)

// LoopState is the committed state of one loop instance.  State is null and
// Version is 0 when the instance does not exist or has not committed yet.
type LoopState struct {
	State   json.RawMessage `json:"state,omitempty"`
	Version int64           `json:"version"`
	// Unchanged is set, and State left out, when the caller already has
	// Version.
	Unchanged bool `json:"unchanged,omitempty"`
}

// getLoopState returns the committed state of the instance of a loop
// function for a key.  it reads only, so a caller sees whatever the last run
// for the key committed.
func (a router) getLoopState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if a.opts.LoopStore == nil {
		_ = publicerr.WriteHTTP(w, publicerr.Errorf(501, "loops are not enabled"))
		return
	}

	auth, err := a.opts.AuthFinder(ctx)
	if err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 401, "No auth found"))
		return
	}

	key := r.URL.Query().Get("key")
	if key == "" {
		_ = publicerr.WriteHTTP(w, publicerr.Errorf(400, "A loop key is required"))
		return
	}

	fns, err := a.API.GetAppFunctions(ctx, chi.URLParam(r, "appName"))
	if err != nil {
		_ = publicerr.WriteHTTP(w, err)
		return
	}

	slug := chi.URLParam(r, "fnSlug")
	for _, fn := range fns {
		if fn.Slug != slug {
			continue
		}

		id := loops.NewID(domain.NewTenant(auth.AccountID(), auth.WorkspaceID()), fn.ID, key)

		snap, err := a.opts.LoopStore.Load(ctx, id)
		if err != nil && !errors.Is(err, loops.ErrNotFound) {
			_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 500, "Unable to load loop state"))
			return
		}

		// an expired record stays in the store until its expiry item
		// deletes it.  the instance is already gone.
		if snap.IsExpired(time.Now()) {
			snap = loops.Snapshot{}
		}

		// a caller that says which version it has gets the state only when
		// a later commit moved it.
		if have, err := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64); err == nil && have > 0 && have == snap.Counter {
			_ = json.NewEncoder(w).Encode(LoopState{Version: snap.Counter, Unchanged: true})
			return
		}

		st := snap.State
		if st == nil {
			st = json.RawMessage("null")
		}

		_ = json.NewEncoder(w).Encode(LoopState{State: st, Version: snap.Counter})
		return
	}

	_ = publicerr.WriteHTTP(w, publicerr.Errorf(404, "Function not found"))
}
