package api

import (
	"bytes"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"sync"

	"github.com/go-chi/chi/v5"
)

// appMutationStripes is the number of locks the app mutation fences of all
// slugs share. A fixed set keeps their memory independent of how many slugs
// requests name.
const appMutationStripes = 256

// appMutationFence returns the fence between deletion and the requests that
// change an app without taking its deploy lock. Such a request holds the read
// side from before its authorization until it has written
// (fenceAppMutation), and deletion holds the write side while it tombstones
// the app and again while it deletes the row. So a request authorized
// against an app finishes before that app is tombstoned or removed: an
// upload cannot recreate a deleted app's data directory, and a write keyed
// by slug or by the slug's directory cannot land on a different app that
// has since taken the slug.
//
// Slugs share the fence by hash, so a deletion can also wait for a mutation
// of an unrelated app. That costs at most the length of one short request:
// nothing that holds the read side reads from the network or waits for
// anything deletion holds. In particular deletion waits for the write side
// while it holds the deploy lock, so a holder of the read side must never
// wait for that lock.
func (s *Server) appMutationFence(slug string) *sync.RWMutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(slug))
	return &s.appMutations[h.Sum32()%appMutationStripes]
}

// fenceAppMutation runs a request on /api/apps/{slug}/... under the read side
// of the slug's appMutationFence, authorization included, for a route whose
// body is JSON of at most MaxJSONBody bytes and whose handler requires the
// caller to manage the app. See fenceAppMutationFor.
func (s *Server) fenceAppMutation(next http.Handler) http.Handler {
	return s.fenceAppMutationUpTo(MaxJSONBody, "request body too large")(next)
}

// fenceAppMutationUpTo is fenceAppMutation for a route that accepts a body of
// at most limit bytes.
func (s *Server) fenceAppMutationUpTo(limit int64, tooLarge string) func(http.Handler) http.Handler {
	return s.fenceAppMutationFor(limit, tooLarge, s.precheckManageApp)
}

// appMutationPrecheck refuses, writing the answer, a request its handler
// would refuse for its app or its caller, and reports whether it may go on.
// It must not signal mutationAuthorized: the handler authorizes again under
// the fence, and that authorization is the one its write relies on.
type appMutationPrecheck func(w http.ResponseWriter, r *http.Request, slug string) bool

// precheckManageApp is the appMutationPrecheck of a handler that authorizes
// with requireManageApp.
func (s *Server) precheckManageApp(w http.ResponseWriter, r *http.Request, slug string) bool {
	app, ok := s.authorizeManageApp(w, r, slug)
	return ok && !refuseTombstonedMutation(w, r, app)
}

// fenceAppMutationFor runs a request on /api/apps/{slug}/... under the read
// side of the slug's appMutationFence, authorization included, for a route
// that accepts a body of at most limit bytes and whose handler authorizes as
// precheck does. The handler runs under the caller's live identity (see
// refreshCaller). The body is read first, so a client that sends it slowly
// does not keep a deletion waiting with the app already stopped. Before that,
// precheck refuses a request its handler would refuse, so a caller who may
// not change the app, or names none, is answered without the server holding
// its body. A body over limit, or over the route's own cap that LimitBody set,
// is refused with 413 tooLarge before the handler runs: one declared longer is
// refused before any of it is read, and one of unknown length is read only
// one byte past limit.
func (s *Server) fenceAppMutationFor(limit int64, tooLarge string, precheck appMutationPrecheck) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return s.bodyBeforeAuthorization(limit, tooLarge, precheck)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fence := s.appMutationFence(chi.URLParam(r, "slug"))
			fence.RLock()
			defer fence.RUnlock()
			// The request may have timed out, or its client gone away, while
			// the fence was held: the caller has been told it failed, so it
			// must not change anything now.
			if err := r.Context().Err(); err != nil {
				writeError(w, http.StatusServiceUnavailable, "request timeout")
				return
			}
			s.withCurrentCaller(next).ServeHTTP(w, r)
		}))
	}
}

// authorizeAfterBody is bodyBeforeAuthorization for a route whose body is JSON
// of at most MaxJSONBody bytes and whose handler requires the caller to manage
// the app.
func (s *Server) authorizeAfterBody(next http.Handler) http.Handler {
	return s.bodyBeforeAuthorization(MaxJSONBody, "request body too large", s.precheckManageApp)(s.withCurrentCaller(next))
}

// callerAfterBody reads a JSON body of at most MaxJSONBody bytes before a
// handler that authorizes by the caller's role or acts on the caller's own
// account, and then runs it under the caller's live identity.
func (s *Server) callerAfterBody(next http.Handler) http.Handler {
	anyCaller := func(http.ResponseWriter, *http.Request, string) bool { return true }
	return s.bodyBeforeAuthorization(MaxJSONBody, "request body too large", anyCaller)(s.withCurrentCaller(next))
}

// bodyBeforeAuthorization reads the request body before the handler runs, so
// the handler authorizes the caller when it is about to act and not when the
// request was opened. A client decides how long its body takes to arrive, and
// a caller who loses the app meanwhile must not change it with a request that
// was already open. A handler that takes the deploy lock also does not hold it
// for as long as a client cares to keep sending. See fenceAppMutationFor for
// precheck, limit and tooLarge. The handler needs withCurrentCaller around it,
// inside any lock the route takes, to authorize the caller as they are then.
func (s *Server) bodyBeforeAuthorization(limit int64, tooLarge string, precheck appMutationPrecheck) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > limit {
				writeError(w, http.StatusRequestEntityTooLarge, tooLarge)
				return
			}
			if !precheck(w, r, chi.URLParam(r, "slug")) {
				return
			}
			if r.Body != nil && r.Body != http.NoBody {
				buf, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
				var capErr *http.MaxBytesError
				if int64(len(buf)) > limit || errors.As(err, &capErr) {
					writeError(w, http.StatusRequestEntityTooLarge, tooLarge)
					return
				}
				rest := io.Reader(r.Body)
				if err != nil {
					rest = errReader{err}
				}
				r.Body = bufferedBody{Reader: io.MultiReader(bytes.NewReader(buf), rest), Closer: r.Body}
			}
			// The caller of a request that timed out while its body arrived
			// has been told it failed, so it must not change anything now.
			if err := r.Context().Err(); err != nil {
				writeError(w, http.StatusServiceUnavailable, "request timeout")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// bufferedBody replays a request body read ahead of its handler.
type bufferedBody struct {
	io.Reader
	io.Closer
}

// errReader returns err, so a handler sees the error reading ahead met.
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
