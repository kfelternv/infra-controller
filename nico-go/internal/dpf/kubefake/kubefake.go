// Package kubefake is a fake Kubernetes API server for tests: an HTTP server
// that stores objects in memory and answers get, list, create, merge patch,
// server-side apply, delete and watch the way an API server does for the
// requests the DPF client sends, including 404 NotFound, 409 AlreadyExists,
// 409 Conflict on a stale resourceVersion or a failed delete precondition,
// finalizers, the status subresource, generations and resource versions.
//
// It is not a Kubernetes cluster. It runs no controllers, no admission, no
// CRD schema validation, no RBAC and no garbage collection, and server-side
// apply is a merge without field ownership.
package kubefake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type object = map[string]any

// key identifies one stored object: the collection path
// (`/apis/<group>/<version>/namespaces/<ns>/<plural>` or the core
// `/api/v1/...` form) and the name.
type key struct{ collection, name string }

type event struct {
	rv         int64
	collection string
	kind       string // ADDED, MODIFIED or DELETED
	object     object
}

// Request is one request the server received.
type Request struct {
	Method      string
	Path        string
	Query       string
	ContentType string
	Body        string
}

// Server is the fake API server.
type Server struct {
	*httptest.Server

	mu       sync.Mutex
	cond     *sync.Cond
	rv       int64
	uid      int64
	objects  map[key]object
	events   []event
	requests []Request
	// fail, when set, is consulted before every request; a non-zero
	// return fails the request with that HTTP status.
	fail func(r *http.Request) int
}

// New starts a fake API server. Close it when done.
func New() *Server {
	s := &Server{objects: map[key]object{}}
	s.cond = sync.NewCond(&s.mu)
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Close stops the server and ends every watch.
func (s *Server) Close() {
	s.Server.CloseClientConnections()
	s.Server.Close()
}

// FailWith makes the server fail the requests for which f returns a non-zero
// HTTP status with that status. nil removes the hook.
func (s *Server) FailWith(f func(r *http.Request) int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = f
}

// Requests returns the requests received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Object returns a copy of a stored object, or nil. collection is the
// collection path, for example
// "/apis/provisioning.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/dpus".
func (s *Server) Object(collection, name string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok := s.objects[key{collection, name}]
	if !ok {
		return nil
	}
	return deepCopy(obj).(object)
}

// Names returns the names of the objects of a collection, sorted.
func (s *Server) Names(collection string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for k := range s.objects {
		if k.collection == collection {
			names = append(names, k.name)
		}
	}
	sort.Strings(names)
	return names
}

// Put stores obj as the API server would after a create and a status
// update: it is how a test seeds an object a controller would own. An
// existing object is replaced.
func (s *Server) Put(collection string, obj map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj = deepCopy(obj).(object)
	meta := metadata(obj)
	name, _ := meta["name"].(string)
	k := key{collection, name}
	kind := "ADDED"
	if old, ok := s.objects[k]; ok {
		kind = "MODIFIED"
		meta["uid"] = metadata(old)["uid"]
		meta["generation"] = metadata(old)["generation"]
	} else {
		s.uid++
		meta["uid"] = fmt.Sprintf("00000000-0000-4000-8000-%012d", s.uid)
		meta["generation"] = float64(1)
		meta["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
	}
	s.store(k, obj, kind)
}

func metadata(obj object) object {
	meta, ok := obj["metadata"].(object)
	if !ok {
		meta = object{}
		obj["metadata"] = meta
	}
	return meta
}

func deepCopy(v any) any {
	switch v := v.(type) {
	case object:
		out := make(object, len(v))
		for k, e := range v {
			out[k] = deepCopy(e)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = deepCopy(e)
		}
		return out
	}
	return v
}

// store saves obj under a new resource version and records the watch event.
// The caller holds s.mu.
func (s *Server) store(k key, obj object, kind string) {
	s.rv++
	metadata(obj)["resourceVersion"] = strconv.FormatInt(s.rv, 10)
	if kind == "DELETED" {
		delete(s.objects, k)
	} else {
		s.objects[k] = obj
	}
	s.events = append(s.events, event{rv: s.rv, collection: k.collection, kind: kind, object: deepCopy(obj).(object)})
	s.cond.Broadcast()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeStatus writes a metav1.Status failure.
func writeStatus(w http.ResponseWriter, code int, reason, message string) {
	writeJSON(w, code, object{
		"kind": "Status", "apiVersion": "v1", "metadata": object{},
		"status": "Failure", "message": message, "reason": reason, "code": code,
	})
}

// parsePath splits a request path into the collection path, the object name
// and the subresource.
func parsePath(path string) (collection, name, sub string, ok bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	// /api/v1/namespaces/<ns>/<plural>[/<name>[/<sub>]]
	// /apis/<group>/<version>/namespaces/<ns>/<plural>[/<name>[/<sub>]]
	var n int
	switch {
	case len(parts) >= 5 && parts[0] == "api" && parts[2] == "namespaces":
		n = 5
	case len(parts) >= 6 && parts[0] == "apis" && parts[3] == "namespaces":
		n = 6
	default:
		return "", "", "", false
	}
	collection = "/" + strings.Join(parts[:n], "/")
	rest := parts[n:]
	switch len(rest) {
	case 0:
	case 1:
		name = rest[0]
	case 2:
		name, sub = rest[0], rest[1]
	default:
		return "", "", "", false
	}
	return collection, name, sub, true
}

// matchesSelector evaluates an equality label selector (`k=v,k2=v2`, also
// `k==v`, `k!=v` and a bare `k` for existence).
func matchesSelector(obj object, selector string) bool {
	if selector == "" {
		return true
	}
	labels, _ := metadata(obj)["labels"].(object)
	for _, term := range strings.Split(selector, ",") {
		term = strings.TrimSpace(term)
		switch {
		case strings.Contains(term, "!="):
			k, v, _ := strings.Cut(term, "!=")
			if got, ok := labels[k].(string); ok && got == v {
				return false
			}
		case strings.Contains(term, "="):
			k, v, _ := strings.Cut(term, "=")
			v = strings.TrimPrefix(v, "=")
			if got, ok := labels[k].(string); !ok || got != v {
				return false
			}
		default:
			if _, ok := labels[term]; !ok {
				return false
			}
		}
	}
	return true
}

// mergePatch is RFC 7386.
func mergePatch(target, patch any) any {
	p, ok := patch.(object)
	if !ok {
		return deepCopy(patch)
	}
	t, ok := target.(object)
	if !ok {
		t = object{}
	}
	for k, v := range p {
		if v == nil {
			delete(t, k)
			continue
		}
		t[k] = mergePatch(t[k], v)
	}
	return t
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.requests = append(s.requests, Request{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		ContentType: r.Header.Get("Content-Type"), Body: string(body),
	})
	fail := s.fail
	s.mu.Unlock()
	if fail != nil {
		if code := fail(r); code != 0 {
			writeStatus(w, code, http.StatusText(code), "injected failure")
			return
		}
	}

	collection, name, sub, ok := parsePath(r.URL.Path)
	if !ok {
		writeStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	plural := collection[strings.LastIndexByte(collection, '/')+1:]
	notFound := func() {
		writeStatus(w, http.StatusNotFound, "NotFound", fmt.Sprintf("%s %q not found", plural, name))
	}

	switch r.Method {
	case http.MethodGet:
		if name == "" {
			if r.URL.Query().Get("watch") == "true" {
				s.watch(w, r, collection)
				return
			}
			s.list(w, r, collection)
			return
		}
		s.mu.Lock()
		obj, ok := s.objects[key{collection, name}]
		if ok {
			obj = deepCopy(obj).(object)
		}
		s.mu.Unlock()
		if !ok {
			notFound()
			return
		}
		writeJSON(w, http.StatusOK, obj)

	case http.MethodPost:
		var obj object
		if err := json.Unmarshal(body, &obj); err != nil || name != "" {
			writeStatus(w, http.StatusBadRequest, "BadRequest", "invalid create request")
			return
		}
		meta := metadata(obj)
		objName, _ := meta["name"].(string)
		if objName == "" {
			writeStatus(w, http.StatusUnprocessableEntity, "Invalid", "metadata.name: Required value")
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		k := key{collection, objName}
		if _, exists := s.objects[k]; exists {
			writeStatus(w, http.StatusConflict, "AlreadyExists", fmt.Sprintf("%s %q already exists", plural, objName))
			return
		}
		s.uid++
		meta["uid"] = fmt.Sprintf("00000000-0000-4000-8000-%012d", s.uid)
		meta["generation"] = float64(1)
		meta["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
		// A create does not persist the status subresource of a custom
		// resource.
		if strings.HasPrefix(collection, "/apis/") {
			delete(obj, "status")
		}
		s.store(k, obj, "ADDED")
		writeJSON(w, http.StatusCreated, obj)

	case http.MethodPatch:
		var patch object
		if err := json.Unmarshal(body, &patch); err != nil || name == "" {
			writeStatus(w, http.StatusBadRequest, "BadRequest", "invalid patch request")
			return
		}
		contentType := r.Header.Get("Content-Type")
		apply := strings.HasPrefix(contentType, "application/apply-patch")
		if !apply && !strings.HasPrefix(contentType, "application/merge-patch+json") {
			writeStatus(w, http.StatusUnsupportedMediaType, "UnsupportedMediaType", "unsupported patch type "+contentType)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		k := key{collection, name}
		current, exists := s.objects[k]
		if !exists {
			if !apply {
				notFound()
				return
			}
			// Server-side apply creates a missing object.
			meta := metadata(patch)
			meta["name"] = name
			s.uid++
			meta["uid"] = fmt.Sprintf("00000000-0000-4000-8000-%012d", s.uid)
			meta["generation"] = float64(1)
			meta["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
			if strings.HasPrefix(collection, "/apis/") {
				delete(patch, "status")
			}
			s.store(k, patch, "ADDED")
			writeJSON(w, http.StatusCreated, patch)
			return
		}
		// A patch that names a resourceVersion is conditional on it.
		if patchMeta, ok := patch["metadata"].(object); ok {
			if want, ok := patchMeta["resourceVersion"].(string); ok && want != "" && want != metadata(current)["resourceVersion"] {
				writeStatus(w, http.StatusConflict, "Conflict", fmt.Sprintf(
					"Operation cannot be fulfilled on %s %q: the object has been modified; please apply your changes to the latest version and try again", plural, name))
				return
			}
		}
		if immutable, _ := current["immutable"].(bool); immutable && plural == "secrets" {
			for _, field := range []string{"data", "stringData", "immutable"} {
				if v, ok := patch[field]; ok && !reflect.DeepEqual(v, current[field]) {
					writeStatus(w, http.StatusUnprocessableEntity, "Invalid", fmt.Sprintf(
						"Secret %q is invalid: %s: Forbidden: field is immutable when `immutable` is set", name, field))
					return
				}
			}
		}
		updated := deepCopy(current).(object)
		oldMeta := metadata(current)
		if sub == "status" {
			// Only the status changes through the status subresource.
			if status, ok := patch["status"]; ok {
				updated["status"] = mergePatch(updated["status"], status)
			}
		} else {
			status, hadStatus := current["status"]
			status = deepCopy(status)
			updated = mergePatch(updated, patch).(object)
			// The main resource of a custom resource ignores status.
			if strings.HasPrefix(collection, "/apis/") {
				if hadStatus {
					updated["status"] = status
				} else {
					delete(updated, "status")
				}
			}
		}
		meta := metadata(updated)
		for _, field := range []string{"name", "uid", "creationTimestamp", "deletionTimestamp"} {
			if v, ok := oldMeta[field]; ok {
				meta[field] = v
			} else {
				delete(meta, field)
			}
		}
		generation, _ := oldMeta["generation"].(float64)
		if !reflect.DeepEqual(updated["spec"], current["spec"]) {
			generation++
		}
		meta["generation"] = generation
		// An object being deleted whose last finalizer is removed goes away.
		if _, deleting := meta["deletionTimestamp"]; deleting {
			if finalizers, _ := meta["finalizers"].([]any); len(finalizers) == 0 {
				s.store(k, updated, "DELETED")
				writeJSON(w, http.StatusOK, updated)
				return
			}
		}
		s.store(k, updated, "MODIFIED")
		writeJSON(w, http.StatusOK, updated)

	case http.MethodDelete:
		s.mu.Lock()
		defer s.mu.Unlock()
		k := key{collection, name}
		current, exists := s.objects[k]
		if !exists {
			notFound()
			return
		}
		var options struct {
			Preconditions *struct {
				UID             string `json:"uid"`
				ResourceVersion string `json:"resourceVersion"`
			} `json:"preconditions"`
		}
		if len(body) > 0 {
			_ = json.Unmarshal(body, &options)
		}
		meta := metadata(current)
		if p := options.Preconditions; p != nil {
			if p.UID != "" && p.UID != meta["uid"] {
				writeStatus(w, http.StatusConflict, "Conflict", fmt.Sprintf(
					"Operation cannot be fulfilled on %s %q: Precondition failed: UID in precondition: %s, UID in object meta: %v", plural, name, p.UID, meta["uid"]))
				return
			}
			if p.ResourceVersion != "" && p.ResourceVersion != meta["resourceVersion"] {
				writeStatus(w, http.StatusConflict, "Conflict", fmt.Sprintf(
					"Operation cannot be fulfilled on %s %q: Precondition failed: ResourceVersion in precondition: %s, ResourceVersion in object meta: %v", plural, name, p.ResourceVersion, meta["resourceVersion"]))
				return
			}
		}
		updated := deepCopy(current).(object)
		if finalizers, _ := meta["finalizers"].([]any); len(finalizers) > 0 {
			if _, deleting := meta["deletionTimestamp"]; !deleting {
				metadata(updated)["deletionTimestamp"] = time.Now().UTC().Format(time.RFC3339)
				s.store(k, updated, "MODIFIED")
			}
			writeJSON(w, http.StatusOK, updated)
			return
		}
		s.store(k, updated, "DELETED")
		writeJSON(w, http.StatusOK, object{"kind": "Status", "apiVersion": "v1", "metadata": object{}, "status": "Success"})

	default:
		writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, collection string) {
	selector := r.URL.Query().Get("labelSelector")
	s.mu.Lock()
	var names []string
	for k := range s.objects {
		if k.collection == collection {
			names = append(names, k.name)
		}
	}
	sort.Strings(names)
	items := []any{}
	for _, name := range names {
		if obj := s.objects[key{collection, name}]; matchesSelector(obj, selector) {
			items = append(items, deepCopy(obj))
		}
	}
	rv := s.rv
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, object{
		"kind": "List", "apiVersion": "v1",
		"metadata": object{"resourceVersion": strconv.FormatInt(rv, 10)},
		"items":    items,
	})
}

// watch streams the events of a collection after the request's
// resourceVersion until the client goes away.
func (s *Server) watch(w http.ResponseWriter, r *http.Request, collection string) {
	selector := r.URL.Query().Get("labelSelector")
	from, _ := strconv.ParseInt(r.URL.Query().Get("resourceVersion"), 10, 64)
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	done := r.Context().Done()
	go func() {
		<-done
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	}()
	enc := json.NewEncoder(w)
	next := 0
	for {
		s.mu.Lock()
		for next >= len(s.events) && r.Context().Err() == nil {
			s.cond.Wait()
		}
		if r.Context().Err() != nil {
			s.mu.Unlock()
			return
		}
		pending := append([]event(nil), s.events[next:]...)
		next = len(s.events)
		s.mu.Unlock()
		for _, e := range pending {
			if e.rv <= from || e.collection != collection || !matchesSelector(e.object, selector) {
				continue
			}
			if err := enc.Encode(object{"type": e.kind, "object": e.object}); err != nil {
				return
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}
