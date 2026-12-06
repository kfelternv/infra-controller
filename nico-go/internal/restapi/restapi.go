// Package restapi serves the part of the NICo REST API that the scale-test
// runner and the site health probe call. It reads and writes the same
// in-memory site as the gRPC API, in process: there is no Temporal workflow
// and no site agent between a REST call and Core.
package restapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/site"
	"github.com/NVIDIA/infra-controller/nico-go/internal/store"
)

type object = map[string]any

// plain collections hold objects as the caller posted them, plus an id.
var plain = map[string]bool{
	"tenant/account": true, "allocation": true, "ipblock": true, "vpc": true,
	"subnet": true, "operating-system": true, "instance/type": true,
}

// API is the REST handler.
type API struct {
	site        *site.Site
	siteID      string
	providerOrg string
	providerID  string

	collections map[string]*store.Table[object]
	tenants     *store.Table[object] // org -> tenant

	mu         sync.RWMutex
	restToCore map[string]string // REST machine id -> Core machine id
	coreToRest sync.Map          // Core machine id -> REST machine id
	sorted     []string          // host ids ordered by REST id
}

// sortedByRESTID orders host ids by their REST id. The order is kept until
// the number of hosts changes, since hosts are never removed.
func (a *API) sortedByRESTID(ids []string) []string {
	a.mu.RLock()
	cached := a.sorted
	a.mu.RUnlock()
	if len(cached) == len(ids) {
		return cached
	}
	sorted := append([]string(nil), ids...)
	sort.Slice(sorted, func(i, j int) bool { return a.restID(sorted[i]) < a.restID(sorted[j]) })
	a.mu.Lock()
	a.sorted = sorted
	a.mu.Unlock()
	return sorted
}

// restID returns the REST id of a Core machine, hashing it only once.
func (a *API) restID(coreID string) string {
	if id, ok := a.coreToRest.Load(coreID); ok {
		return id.(string)
	}
	id := MachineRESTID(coreID)
	a.coreToRest.Store(coreID, id)
	return id
}

// New returns the REST API of s. siteID is the id of the single site and
// providerOrg the org that owns it.
func New(s *site.Site, siteID, providerOrg string) *API {
	a := &API{
		site: s, siteID: siteID, providerOrg: providerOrg, providerID: site.NewUUID(),
		collections: make(map[string]*store.Table[object]),
		tenants:     store.NewTable[object](),
		restToCore:  make(map[string]string),
	}
	for name := range plain {
		a.collections[name] = store.NewTable[object]()
	}
	return a
}

// MachineRESTID is the REST id of a Core machine: a UUID derived from the
// Core id, so it is stable without a table of its own.
func MachineRESTID(coreID string) string {
	sum := sha256.Sum256([]byte(coreID))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

func (a *API) coreMachineID(restID string) (string, bool) {
	a.mu.RLock()
	id, ok := a.restToCore[restID]
	a.mu.RUnlock()
	if ok {
		return id, true
	}
	// Not seen yet: index every host once and look again.
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, coreID := range a.site.MachineIDs(false, false) {
		a.restToCore[a.restID(coreID)] = coreID
	}
	id, ok = a.restToCore[restID]
	return id, ok
}

type apiError struct {
	Message string `json:"message"`
	Data    any    `json:"data"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, apiError{Message: message})
}

func failErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, site.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, site.ErrInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, site.ErrAlreadyExists), errors.Is(err, site.ErrPrecondition), errors.Is(err, site.ErrExhausted):
		code = http.StatusConflict
	}
	fail(w, code, err.Error())
}

func decode(r *http.Request) (object, error) {
	body := object{}
	if r.Body == nil || r.ContentLength == 0 {
		return body, nil
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 16<<20)).Decode(&body); err != nil {
		return nil, err
	}
	return body, nil
}

// page writes one page of rows with the X-Pagination header.
func page[T any](w http.ResponseWriter, r *http.Request, rows []T) {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("pageSize"))
	if size <= 0 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	number, _ := strconv.Atoi(q.Get("pageNumber"))
	if number <= 0 {
		number = 1
	}
	total := len(rows)
	start := min((number-1)*size, total)
	end := min(start+size, total)
	header := object{"pageNumber": number, "pageSize": size, "total": total, "orderBy": nil}
	if order := q.Get("orderBy"); order != "" {
		header["orderBy"] = order
	}
	raw, _ := json.Marshal(header)
	w.Header().Set("X-Pagination", string(raw))
	out := rows[start:end]
	if out == nil {
		out = []T{}
	}
	writeJSON(w, http.StatusOK, out)
}

// ServeHTTP routes /v2/org/{org}/nico/{resource...}.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 || parts[0] != "v2" || parts[1] != "org" || parts[3] != "nico" {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		fail(w, http.StatusUnauthorized, "missing bearer token")
		return
	}
	org, rest := parts[2], parts[4:]
	switch rest[0] {
	case "machine":
		a.machines(w, r, rest[1:])
	case "instance":
		if len(rest) > 1 && rest[1] == "type" {
			a.instanceTypes(w, r, rest[2:])
			return
		}
		a.instances(w, r, org, rest[1:])
	case "tenant":
		if len(rest) == 2 && rest[1] == "current" {
			writeJSON(w, http.StatusOK, a.tenant(org))
			return
		}
		a.resource(w, r, "tenant/account", rest[2:])
	case "site":
		a.sites(w, r, rest[1:])
	case "allocation":
		a.allocations(w, r, rest[1:])
	case "rack", "tray":
		page(w, r, []object{})
	default:
		if plain[rest[0]] {
			a.resource(w, r, rest[0], rest[1:])
			return
		}
		fail(w, http.StatusNotFound, "not found")
	}
}

func (a *API) tenant(org string) object {
	if t, ok := a.tenants.Get(org); ok {
		return t
	}
	a.tenants.Insert(org, object{"id": site.NewUUID(), "org": org})
	t, _ := a.tenants.Get(org)
	return t
}

func (a *API) provider() object { return object{"id": a.providerID, "org": a.providerOrg} }

func (a *API) sites(w http.ResponseWriter, r *http.Request, rest []string) {
	s := object{
		"id": a.siteID, "name": "nico-go", "status": "Registered",
		"infrastructureProviderId": a.providerID, "infrastructureProvider": a.provider(),
	}
	if len(rest) == 0 {
		page(w, r, []object{s})
		return
	}
	if rest[0] != a.siteID {
		fail(w, http.StatusNotFound, "site not found")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// resource serves a plain collection: create, list, get, patch and delete.
func (a *API) resource(w http.ResponseWriter, r *http.Request, name string, rest []string) {
	t := a.collections[name]
	if len(rest) == 0 {
		switch r.Method {
		case http.MethodGet:
			siteID := r.URL.Query().Get("siteId")
			rows := t.Filter(func(o object) bool {
				s, has := o["siteId"]
				return siteID == "" || !has || s == siteID
			})
			page(w, r, rows)
		case http.MethodPost:
			body, err := decode(r)
			if err != nil {
				fail(w, http.StatusBadRequest, "Failed to parse request data, potentially invalid structure")
				return
			}
			body["id"] = site.NewUUID()
			body["status"] = "Ready"
			body["created"] = time.Now().UTC().Format(time.RFC3339Nano)
			t.Insert(body["id"].(string), body)
			writeJSON(w, http.StatusCreated, body)
		default:
			fail(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	id := rest[0]
	switch r.Method {
	case http.MethodGet:
		row, ok := t.Get(id)
		if !ok {
			fail(w, http.StatusNotFound, name+" not found")
			return
		}
		writeJSON(w, http.StatusOK, row)
	case http.MethodPatch:
		body, err := decode(r)
		if err != nil {
			fail(w, http.StatusBadRequest, "Failed to parse request data, potentially invalid structure")
			return
		}
		var updated object
		if !t.Update(id, func(o object) object {
			updated = merge(o, body)
			return updated
		}) {
			fail(w, http.StatusNotFound, name+" not found")
			return
		}
		writeJSON(w, http.StatusOK, updated)
	case http.MethodDelete:
		if !t.Delete(id) {
			fail(w, http.StatusNotFound, name+" not found")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func merge(base, patch object) object {
	out := make(object, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		out[k] = v
	}
	return out
}

// ---- machines ----

func (a *API) machineJSON(m site.Machine) object {
	status := "Initializing"
	switch m.State {
	case site.StateReady:
		status = "Ready"
	case site.StateAssigned:
		status = "InUse"
	case site.StateFailed:
		status = "Error"
	}
	labels := m.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	usable, _ := a.site.Allocatable(m)
	out := object{
		"id": a.restID(m.ID), "controllerMachineId": m.ID, "siteId": a.siteID,
		"infrastructureProviderId": a.providerID, "instanceTypeId": nil, "instanceId": nil, "tenantId": nil,
		"labels": labels, "isUsableByTenant": usable, "status": status, "machineCapabilities": []object{},
		"vendor": m.Vendor, "productName": m.Model, "serialNumber": m.Serial,
		"created": m.Created.UTC().Format(time.RFC3339Nano), "updated": m.Updated.UTC().Format(time.RFC3339Nano),
	}
	if m.InstanceTypeID != "" {
		out["instanceTypeId"] = m.InstanceTypeID
	}
	if m.InstanceID != "" {
		out["instanceId"] = m.InstanceID
		if inst, ok := a.site.Instance(m.InstanceID); ok {
			out["tenantId"] = a.tenant(inst.TenantOrg)["id"]
		}
	}
	return out
}

func (a *API) machines(w http.ResponseWriter, r *http.Request, rest []string) {
	if len(rest) == 0 {
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		ids := a.site.MachineIDs(false, false)
		if r.URL.Query().Get("orderBy") == "ID_ASC" {
			ids = a.sortedByRESTID(ids)
		}
		// Read and render only the page that is returned.
		q := r.URL.Query()
		size, _ := strconv.Atoi(q.Get("pageSize"))
		number, _ := strconv.Atoi(q.Get("pageNumber"))
		if size <= 0 {
			size = 20
		}
		size = min(size, 100)
		number = max(number, 1)
		start, end := min((number-1)*size, len(ids)), min(number*size, len(ids))
		rows := make([]object, len(ids))
		for i, m := range a.site.Machines(ids[start:end]) {
			rows[start+i] = a.machineJSON(m)
		}
		page(w, r, rows)
		return
	}
	coreID, ok := a.coreMachineID(rest[0])
	if !ok {
		fail(w, http.StatusNotFound, "machine not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPatch:
		body, err := decode(r)
		if err != nil {
			fail(w, http.StatusBadRequest, "Failed to parse request data, potentially invalid structure")
			return
		}
		if raw, ok := body["labels"].(map[string]any); ok {
			labels := make(map[string]string, len(raw))
			for k, v := range raw {
				labels[k] = fmt.Sprint(v)
			}
			if err := a.site.SetMachineLabels(coreID, labels); err != nil {
				failErr(w, err)
				return
			}
		}
	default:
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	m, _ := a.site.Machine(coreID)
	writeJSON(w, http.StatusOK, a.machineJSON(m))
}

// ---- instance types and allocations ----

func (a *API) instanceTypes(w http.ResponseWriter, r *http.Request, rest []string) {
	// instance/type/{id}/machine[/{machineId}]
	if len(rest) >= 2 && rest[1] == "machine" {
		typeID := rest[0]
		if _, ok := a.collections["instance/type"].Get(typeID); !ok {
			fail(w, http.StatusNotFound, "instance type not found")
			return
		}
		switch {
		case r.Method == http.MethodPost && len(rest) == 2:
			body, err := decode(r)
			if err != nil {
				fail(w, http.StatusBadRequest, "Failed to parse request data, potentially invalid structure")
				return
			}
			ids, _ := body["machineIds"].([]any)
			out := make([]object, 0, len(ids))
			for _, raw := range ids {
				coreID, ok := a.coreMachineID(fmt.Sprint(raw))
				if !ok {
					fail(w, http.StatusNotFound, fmt.Sprintf("machine %v not found", raw))
					return
				}
				if err := a.site.SetInstanceType(coreID, typeID); err != nil {
					failErr(w, err)
					return
				}
				out = append(out, object{"id": site.NewUUID(), "machineId": raw, "instanceTypeId": typeID})
			}
			writeJSON(w, http.StatusCreated, out)
		case r.Method == http.MethodDelete && len(rest) == 3:
			coreID, ok := a.coreMachineID(rest[2])
			if !ok {
				fail(w, http.StatusNotFound, "machine not found")
				return
			}
			if err := a.site.SetInstanceType(coreID, ""); err != nil {
				failErr(w, err)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			fail(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	if len(rest) == 1 && r.Method == http.MethodGet {
		row, ok := a.collections["instance/type"].Get(rest[0])
		if !ok {
			fail(w, http.StatusNotFound, "instance type not found")
			return
		}
		out := merge(row, object{"infrastructureProviderId": a.providerID, "infrastructureProvider": a.provider()})
		if r.URL.Query().Get("includeAllocationStats") == "true" {
			out["allocationStats"] = a.allocationStats(rest[0])
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	a.resource(w, r, "instance/type", rest)
}

// allocationStats counts what a tenant can still take of an instance type.
func (a *API) allocationStats(typeID string) object {
	total := 0
	a.collections["allocation"].Scan(func(alloc object) bool {
		constraints, _ := alloc["allocationConstraints"].([]any)
		for _, raw := range constraints {
			c, _ := raw.(map[string]any)
			if c["resourceType"] == "InstanceType" && c["resourceTypeId"] == typeID {
				if n, ok := c["constraintValue"].(float64); ok {
					total += int(n)
				}
			}
		}
		return true
	})
	assigned, used, free := 0, 0, 0
	a.site.ScanMachines(func(m site.Machine) bool {
		if m.InstanceTypeID != typeID {
			return true
		}
		assigned++
		if m.InstanceID != "" {
			used++
		} else if ok, _ := a.site.Allocatable(m); ok {
			free++
		}
		return true
	})
	unused := max(total-used, 0)
	return object{"assigned": assigned, "total": total, "used": used, "unused": unused, "unusedUsable": min(unused, free)}
}

func (a *API) allocations(w http.ResponseWriter, r *http.Request, rest []string) {
	t := a.collections["allocation"]
	// allocation/{id}/constraint/{cid}
	if len(rest) == 4 && rest[2] == "constraint" && r.Method == http.MethodPatch {
		body, err := decode(r)
		if err != nil {
			fail(w, http.StatusBadRequest, "Failed to parse request data, potentially invalid structure")
			return
		}
		var found object
		t.Update(rest[0], func(alloc object) object {
			constraints, _ := alloc["allocationConstraints"].([]any)
			updated := make([]any, len(constraints))
			for i, raw := range constraints {
				c, _ := raw.(map[string]any)
				if c["id"] == rest[3] {
					c = merge(c, body)
					found = c
				}
				updated[i] = c
			}
			return merge(alloc, object{"allocationConstraints": updated})
		})
		if found == nil {
			fail(w, http.StatusNotFound, "allocation constraint not found")
			return
		}
		writeJSON(w, http.StatusOK, found)
		return
	}
	if len(rest) == 0 && r.Method == http.MethodPost {
		body, err := decode(r)
		if err != nil {
			fail(w, http.StatusBadRequest, "Failed to parse request data, potentially invalid structure")
			return
		}
		constraints, _ := body["allocationConstraints"].([]any)
		for _, raw := range constraints {
			if c, ok := raw.(map[string]any); ok {
				c["id"] = site.NewUUID()
			}
		}
		body["id"] = site.NewUUID()
		body["status"] = "Ready"
		t.Insert(body["id"].(string), body)
		writeJSON(w, http.StatusCreated, body)
		return
	}
	a.resource(w, r, "allocation", rest)
}

// ---- instances ----

func (a *API) instanceJSON(i site.Instance) object {
	status := "Ready"
	if i.Terminating {
		status = "Terminating"
	}
	return object{
		"id": i.ID, "controllerInstanceId": i.ID, "name": i.Name, "siteId": a.siteID,
		"tenantId": a.tenant(i.TenantOrg)["id"], "machineId": a.restID(i.MachineID),
		"instanceTypeId": i.InstanceTypeID, "status": status, "labels": i.Labels,
		"created": i.Created.UTC().Format(time.RFC3339Nano),
	}
}

func stringMap(v any) map[string]string {
	raw, _ := v.(map[string]any)
	out := make(map[string]string, len(raw))
	for k, val := range raw {
		out[k] = fmt.Sprint(val)
	}
	return out
}

func (a *API) instances(w http.ResponseWriter, r *http.Request, org string, rest []string) {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		all := a.site.Instances(nil)
		rows := make([]object, 0, len(all))
		for _, i := range all {
			if i.TenantOrg == org {
				rows = append(rows, a.instanceJSON(i))
			}
		}
		if r.URL.Query().Get("orderBy") == "NAME_ASC" {
			sort.Slice(rows, func(i, j int) bool { return rows[i]["name"].(string) < rows[j]["name"].(string) })
		}
		page(w, r, rows)
	case r.Method == http.MethodPost && (len(rest) == 0 || (len(rest) == 1 && rest[0] == "batch")):
		body, err := decode(r)
		if err != nil {
			fail(w, http.StatusBadRequest, "Failed to parse request data, potentially invalid structure")
			return
		}
		batch := len(rest) == 1
		req := site.AllocateRequest{
			TenantOrg: org, Count: 1, Selector: stringMap(body["machineLabelSelector"]), Labels: stringMap(body["labels"]),
		}
		req.InstanceTypeID, _ = body["instanceTypeId"].(string)
		if batch {
			req.NamePrefix, _ = body["namePrefix"].(string)
			if n, ok := body["count"].(float64); ok {
				req.Count = int(n)
			}
		} else {
			req.NamePrefix, _ = body["name"].(string)
			if id, ok := body["machineId"].(string); ok && id != "" {
				coreID, found := a.coreMachineID(id)
				if !found {
					fail(w, http.StatusNotFound, "machine not found")
					return
				}
				req.MachineID = coreID
			}
		}
		created, err := a.site.Allocate(req)
		if err != nil {
			failErr(w, err)
			return
		}
		if !batch {
			writeJSON(w, http.StatusCreated, a.instanceJSON(created[0]))
			return
		}
		out := make([]object, len(created))
		for i, inst := range created {
			out[i] = a.instanceJSON(inst)
		}
		writeJSON(w, http.StatusCreated, out)
	case len(rest) == 1 && r.Method == http.MethodGet:
		inst, ok := a.site.Instance(rest[0])
		if !ok {
			fail(w, http.StatusNotFound, "instance not found")
			return
		}
		writeJSON(w, http.StatusOK, a.instanceJSON(inst))
	case len(rest) == 1 && r.Method == http.MethodDelete:
		if err := a.site.Release(rest[0]); err != nil {
			failErr(w, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
