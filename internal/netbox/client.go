// Package netbox is a small NetBox REST client built for slow servers. NetBox on
// a Raspberry Pi takes about 0.6 s per answer however small, so each endpoint is
// fetched whole on first use, lookups are answered from that copy, and every
// write updates it. A lookup the copy can't answer still asks NetBox, so a filter
// read differently here can never lead to a duplicate.
//
// Errors are sticky: after the first failed request every later call does
// nothing and returns an empty object, and Err reports what went wrong. That
// keeps long sequences of lookups and writes readable.
package netbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Obj is one NetBox object as the API returns it.
type Obj = map[string]any

// Changes counts the writes made (or, in a dry run, that would be made).
type Changes struct{ Created, Updated, Deleted int }

// Total is the number of writes.
func (c Changes) Total() int { return c.Created + c.Updated + c.Deleted }

// Stat is the count and time of the requests to one endpoint.
type Stat struct {
	Count int
	Time  time.Duration
}

// Client talks to one NetBox.
type Client struct {
	base, token, host string
	http              *http.Client

	// DryRun reports writes without making them.
	DryRun bool
	// Debug, if set, gets one line per write.
	Debug io.Writer
	// Message is sent as changelog_message on every write, so NetBox's
	// changelog says why the change was made.
	Message string

	Changes Changes
	Calls   map[string]*Stat // "GET dcim/interfaces" -> requests made

	err   error
	cache map[string]map[int]Obj
	fake  int
}

// New returns a client for NetBox at base (e.g. https://nb.jjforge.io). host, if
// set, is sent as the Host header, for reaching NetBox by a service address.
func New(base, token, host string) *Client {
	return &Client{
		base: strings.TrimRight(base, "/"), token: token, host: host,
		http:  &http.Client{Timeout: 60 * time.Second},
		Calls: map[string]*Stat{}, cache: map[string]map[int]Obj{},
	}
}

// Err is the first error the client hit, or nil.
func (c *Client) Err() error { return c.err }

// Fail records err as the client's error, if it has none yet, so later calls stop.
func (c *Client) Fail(err error) {
	if c.err == nil {
		c.err = err
	}
}

// Writing to the key changes fields on the listed endpoints (a new cable changes
// the "cable" field of both ends), so their copies are dropped.
var touches = map[string][]string{
	"dcim/cables/":      {"dcim/interfaces/", "dcim/front-ports/", "dcim/rear-ports/"},
	"dcim/front-ports/": {"dcim/rear-ports/"},
	"dcim/device-bays/": {"dcim/devices/"},
}

var idPath = regexp.MustCompile(`^(.*?/)(\d+)/$`)

// endpoint splits "dcim/cables/12/" into ("dcim/cables/", 12).
func endpoint(path string) (string, int) {
	path, _, _ = strings.Cut(path, "?")
	if m := idPath.FindStringSubmatch(path); m != nil {
		id, _ := strconv.Atoi(m[2])
		return m[1], id
	}
	return path, 0
}

func (c *Client) request(ctx context.Context, method, path string, body any) (any, error) {
	start := time.Now()
	base, _ := endpoint(path)
	k := method + " " + strings.TrimSuffix(base, "/")
	defer func() {
		s := c.Calls[k]
		if s == nil {
			s = &Stat{}
			c.Calls[k] = s
		}
		s.Count++
		s.Time += time.Since(start)
	}()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/"+strings.TrimLeft(path, "/"), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if c.host != "" {
		req.Host = c.host
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		msg := string(data)
		if len(msg) > 600 {
			msg = msg[:600]
		}
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, msg)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	return out, nil
}

// api makes one request, unless an earlier one failed. Writes go through write.
func (c *Client) api(ctx context.Context, method, path string, body any) any {
	if c.err != nil {
		return nil
	}
	out, err := c.request(ctx, method, path, body)
	if err != nil {
		c.err = err
		return nil
	}
	return out
}

// All returns every object at an endpoint ("dcim/devices/"), fetched once.
func (c *Client) All(ctx context.Context, path string) map[int]Obj {
	if objs, ok := c.cache[path]; ok {
		return objs
	}
	objs := map[int]Obj{}
	next := path + "?limit=1000"
	for next != "" && c.err == nil {
		r, _ := c.api(ctx, http.MethodGet, next, nil).(map[string]any)
		results, _ := r["results"].([]any)
		for _, o := range results {
			if o, ok := o.(Obj); ok {
				objs[ID(o)] = o
			}
		}
		next = ""
		if n, ok := r["next"].(string); ok && n != "" {
			if _, rest, found := strings.Cut(n, "/api/"); found {
				next = rest
			}
		}
	}
	if c.err != nil {
		return objs
	}
	c.cache[path] = objs
	return objs
}

// List is All sorted by id, for stable output.
func (c *Client) List(ctx context.Context, path string) []Obj {
	all := c.All(ctx, path)
	ids := make([]int, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	out := make([]Obj, len(ids))
	for i, id := range ids {
		out[i] = all[id]
	}
	return out
}

// Find returns the first object at path matching every query, or nil. A key
// ending in _id matches a nested object's id (device_id matches device.id).
func (c *Client) Find(ctx context.Context, path string, q map[string]any) Obj {
	for _, o := range c.List(ctx, path) {
		if Matches(o, q) {
			return o
		}
	}
	if c.err != nil {
		return nil
	}
	// Not in the copy: ask NetBox.
	v := url.Values{}
	for k, x := range q {
		v.Set(k, str(x))
	}
	r, _ := c.api(ctx, http.MethodGet, path+"?"+v.Encode()+"&limit=2", nil).(map[string]any)
	results, _ := r["results"].([]any)
	if len(results) == 0 {
		return nil
	}
	o, _ := results[0].(Obj)
	if o != nil && c.cache[path] != nil {
		c.cache[path][ID(o)] = o
	}
	return o
}

// Get returns one object by id.
func (c *Client) Get(ctx context.Context, path string, id int) Obj {
	if o, ok := c.All(ctx, path)[id]; ok {
		return o
	}
	o, _ := c.api(ctx, http.MethodGet, fmt.Sprintf("%s%d/", path, id), nil).(Obj)
	return o
}

// Create posts a new object.
func (c *Client) Create(ctx context.Context, path string, body Obj) Obj {
	c.Changes.Created++
	c.debug("create", path, body["name"], body)
	return c.write(ctx, http.MethodPost, path, body)
}

// Update patches the fields in diff.
func (c *Client) Update(ctx context.Context, path string, o Obj, diff Obj) Obj {
	c.Changes.Updated++
	show := Obj{}
	for k, v := range diff {
		show[k] = []any{o[k], v}
	}
	c.debug("update", path, Display(o), show)
	return c.write(ctx, http.MethodPatch, fmt.Sprintf("%s%d/", path, ID(o)), diff)
}

// Delete removes an object.
func (c *Client) Delete(ctx context.Context, path string, id int) {
	c.Changes.Deleted++
	c.debug("delete", path, id, nil)
	c.write(ctx, http.MethodDelete, fmt.Sprintf("%s%d/", path, id), nil)
}

func (c *Client) debug(what, path string, name, body any) {
	if c.Debug == nil {
		return
	}
	b, _ := json.Marshal(body)
	s := string(b)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	_, _ = fmt.Fprintf(c.Debug, "%s %s %v %s\n", what, path, name, s)
}

func (c *Client) write(ctx context.Context, method, path string, body Obj) Obj {
	if c.err != nil {
		return Obj{}
	}
	if body != nil && c.Message != "" {
		body = clone(body)
		body["changelog_message"] = c.Message
	}
	base, id := endpoint(path)
	var res Obj
	if c.DryRun {
		res = c.pretend(method, base, id, body)
	} else {
		var payload any // a nil Obj inside an interface would be sent as "null"
		if body != nil {
			payload = body
		}
		out := c.api(ctx, method, path, payload)
		if c.err != nil {
			return Obj{}
		}
		res, _ = out.(Obj)
	}
	if objs := c.cache[base]; objs != nil {
		switch {
		case method == http.MethodDelete:
			delete(objs, id)
		case res != nil:
			objs[ID(res)] = res
		}
	}
	for _, other := range touches[base] {
		delete(c.cache, other)
	}
	if res == nil {
		res = Obj{}
	}
	return res
}

// pretend works out what a write would return, for a dry run: the body merged
// into the cached object, with a made-up negative id for new objects.
func (c *Client) pretend(method, base string, id int, body Obj) Obj {
	switch method {
	case http.MethodPost:
		c.fake--
		o := clone(body)
		o["id"] = json.Number(strconv.Itoa(c.fake))
		return o
	case http.MethodPatch:
		o := clone(c.cache[base][id])
		for k, v := range body {
			o[k] = v
		}
		o["id"] = json.Number(strconv.Itoa(id))
		return o
	}
	return nil
}

// Ensure finds the object matching lookup and patches the fields of data (and
// the lookup's own fields, other than *_id filters) that differ, or creates it.
func (c *Client) Ensure(ctx context.Context, path string, lookup, data Obj) Obj {
	o := c.Find(ctx, path, lookup)
	want := Obj{}
	for k, v := range lookup {
		if !strings.HasSuffix(k, "_id") && !strings.Contains(k, "__") {
			want[k] = v
		}
	}
	for k, v := range data {
		want[k] = v
	}
	if c.err != nil {
		return Obj{}
	}
	if o == nil {
		return c.Create(ctx, path, want)
	}
	if diff := Diff(o, want); len(diff) > 0 {
		return c.Update(ctx, path, o, diff)
	}
	return o
}

// Journal adds a journal entry to an object (kind: info, success, warning, danger).
func (c *Client) Journal(ctx context.Context, objectType string, id int, kind, text string) {
	c.Create(ctx, "extras/journal-entries/", Obj{
		"assigned_object_type": objectType, "assigned_object_id": id, "kind": kind, "comments": text,
	})
}

// Diff returns the fields of want whose value differs from o's.
func Diff(o, want Obj) Obj {
	diff := Obj{}
	for k, v := range want {
		cur := Current(o, k)
		if l, ok := cur.([]any); ok && len(l) > 0 {
			if _, isObj := l[0].(Obj); isObj {
				ids := make([]float64, 0, len(l))
				for _, x := range l {
					ids = append(ids, num(ID(x.(Obj))))
				}
				slices.Sort(ids)
				cur = ids
				v = sortedNums(v)
			}
		}
		if k == "mac_address" {
			cur, v = lower(cur), lower(v) // NetBox stores MACs in upper case
		}
		if !Equal(cur, v) {
			diff[k] = want[k]
		}
	}
	return diff
}

// Current is the comparable value of field k: a nested object counts as its id,
// or as its value for choice fields such as status.
func Current(o Obj, k string) any {
	cur := o[k]
	if m, ok := cur.(Obj); ok {
		if id, ok := m["id"]; ok {
			return id
		}
		if v, ok := m["value"]; ok {
			return v
		}
	}
	return cur
}

// Matches reports whether o has every field in q.
func Matches(o Obj, q map[string]any) bool {
	for k, v := range q {
		var cur any
		if strings.HasSuffix(k, "_id") {
			cur = o[strings.TrimSuffix(k, "_id")]
			if m, ok := cur.(Obj); ok {
				cur = m["id"]
			}
		} else {
			cur = o[k]
			if m, ok := cur.(Obj); ok {
				cur = m["value"]
				if cur == nil {
					cur = m["id"]
				}
			}
		}
		a, b := str(cur), str(v)
		if k == "mac_address" {
			a, b = strings.ToLower(a), strings.ToLower(b)
		}
		if a != b {
			return false
		}
	}
	return true
}

// Equal compares two JSON-ish values, treating all numbers alike.
func Equal(a, b any) bool {
	return equalNorm(norm(a), norm(b))
}

func equalNorm(a, b any) bool {
	switch x := a.(type) {
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equalNorm(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k := range x {
			if !equalNorm(x[k], y[k]) {
				return false
			}
		}
		return true
	}
	return a == b
}

// norm turns every number into a float64 and every slice into []any.
func norm(v any) any {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return x.String()
		}
		return f
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case float32:
		return float64(x)
	case []int:
		out := make([]any, len(x))
		for i, n := range x {
			out[i] = float64(n)
		}
		return out
	case []float64:
		out := make([]any, len(x))
		for i, n := range x {
			out[i] = n
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = norm(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = norm(e)
		}
		return out
	}
	return v
}

func sortedNums(v any) any {
	l, ok := norm(v).([]any)
	if !ok {
		return v
	}
	out := make([]float64, 0, len(l))
	for _, x := range l {
		f, ok := x.(float64)
		if !ok {
			return v
		}
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

// Num is a JSON number as a float64, 0 if v isn't one.
func Num(v any) float64 { return num(v) }

func num(v any) float64 {
	f, _ := norm(v).(float64)
	return f
}

func lower(v any) any {
	if s, ok := v.(string); ok {
		return strings.ToLower(s)
	}
	return v
}

// str formats a value the way a query string would carry it.
func str(v any) string {
	switch x := norm(v).(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func clone(o Obj) Obj {
	out := make(Obj, len(o)+1)
	for k, v := range o {
		out[k] = v
	}
	return out
}

// ID is an object's id, 0 if it has none.
func ID(o Obj) int {
	if o == nil {
		return 0
	}
	return int(num(o["id"]))
}

// Ref is the id of a nested object field (o["device"]["id"]), 0 if unset.
func Ref(o Obj, k string) int {
	m, _ := o[k].(Obj)
	return ID(m)
}

// Str is a string field, or a nested object's name or value.
func Str(o Obj, k string) string {
	switch x := o[k].(type) {
	case string:
		return x
	case Obj:
		for _, f := range []string{"value", "name", "display"} {
			if s, ok := x[f].(string); ok {
				return s
			}
		}
	}
	return ""
}

// Display is an object's name for messages.
func Display(o Obj) string {
	for _, f := range []string{"display", "name", "address"} {
		if s, ok := o[f].(string); ok && s != "" {
			return s
		}
	}
	return strconv.Itoa(ID(o))
}

// ErrNoToken is returned when no API token is set.
var ErrNoToken = errors.New("set NETBOX_TOKEN")
