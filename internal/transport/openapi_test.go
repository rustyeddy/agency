package transport

// docs/openapi.json describes the executing API. These tests compare it with the
// routes, the answers and the bodies, so that neither changes alone.

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/model"
)

type jsonObject = map[string]any

// apiDoc is the document.
type apiDoc struct {
	t    *testing.T
	root jsonObject
}

func readDoc(t *testing.T) apiDoc {
	t.Helper()
	data, err := os.ReadFile("../../docs/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	d := apiDoc{t: t}
	if err := json.Unmarshal(data, &d.root); err != nil {
		t.Fatal(err)
	}
	if d.root["openapi"] != "3.1.0" {
		t.Errorf("openapi = %v", d.root["openapi"])
	}
	return d
}

// at is the object at a path of names, which must be there.
func (d apiDoc) at(from jsonObject, names ...string) jsonObject {
	d.t.Helper()
	for _, name := range names {
		next, ok := from[name].(jsonObject)
		if !ok {
			d.t.Fatalf("the document has no object %q of %v", name, names)
		}
		from = next
	}
	return from
}

// resolve follows the references of an object.
func (d apiDoc) resolve(o jsonObject) jsonObject {
	d.t.Helper()
	for {
		ref, ok := o["$ref"].(string)
		if !ok {
			return o
		}
		path, local := strings.CutPrefix(ref, "#/")
		if !local {
			d.t.Fatalf("reference %q", ref)
		}
		o = d.at(d.root, strings.Split(path, "/")...)
	}
}

func (d apiDoc) schema(name string) jsonObject {
	d.t.Helper()
	return d.at(d.root, "components", "schemas", name)
}

func (d apiDoc) operation(rt route) jsonObject {
	d.t.Helper()
	return d.at(d.root, "paths", rt.path, strings.ToLower(rt.method))
}

// requestSchema is the schema of the body of an operation, or nil without one.
func (d apiDoc) requestSchema(rt route) jsonObject {
	d.t.Helper()
	op := d.operation(rt)
	if op["requestBody"] == nil {
		return nil
	}
	return d.resolve(d.at(op, "requestBody", "content", "application/json", "schema"))
}

// requiredOf is the sorted names a schema requires.
func requiredOf(schema jsonObject) []string {
	var names []string
	list, _ := schema["required"].([]any)
	for _, name := range list {
		s, _ := name.(string)
		names = append(names, s)
	}
	slices.Sort(names)
	return names
}

// sample is a value with every member the schema describes.
func (d apiDoc) sample(schema jsonObject) any {
	d.t.Helper()
	schema = d.resolve(schema)
	switch schema["type"] {
	case nil:
		return jsonObject{"n": 1}
	case "string":
		return "s"
	case "integer", "number":
		return 1
	case "boolean":
		return true
	case "array":
		return []any{d.sample(d.at(schema, "items"))}
	}
	out := jsonObject{}
	properties, ok := schema["properties"].(jsonObject)
	if !ok {
		out["s"] = d.sample(d.at(schema, "additionalProperties"))
		return out
	}
	for name := range properties {
		out[name] = d.sample(d.at(properties, name))
	}
	return out
}

// check compares a value with its schema. Every member must be described. Of a
// full value every described member is there, and of another one exactly the
// required ones.
func (d apiDoc) check(where string, schema jsonObject, value any, full bool) {
	d.t.Helper()
	schema = d.resolve(schema)
	wrong := func() { d.t.Errorf("%s: %v is not as described: %v", where, value, schema) }
	switch schema["type"] {
	case nil: // Any JSON value.
		if !strings.HasSuffix(where, ".input") && !strings.HasSuffix(where, ".output") {
			d.t.Errorf("%s: a schema without a type", where)
		}
	case "string":
		s, ok := value.(string)
		_, err := time.Parse(time.RFC3339Nano, s)
		if !ok || (schema["format"] == "date-time") != (err == nil) {
			wrong()
		}
	case "integer", "number":
		n, ok := value.(json.Number)
		if !ok || strings.ContainsAny(n.String(), ".eE") != (schema["type"] == "number") {
			wrong()
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			wrong()
		}
	case "array":
		list, ok := value.([]any)
		if !ok || len(list) == 0 {
			wrong()
		}
		for _, v := range list {
			d.check(where+"[]", d.at(schema, "items"), v, full)
		}
	case "object":
		object, ok := value.(jsonObject)
		if !ok {
			wrong()
			return
		}
		properties, named := schema["properties"].(jsonObject)
		if !named {
			if len(object) == 0 {
				wrong()
			}
			for key, v := range object {
				d.check(where+"."+key, d.at(schema, "additionalProperties"), v, full)
			}
			return
		}
		for name, v := range object {
			if _, ok := properties[name]; !ok {
				d.t.Errorf("%s.%s is not described", where, name)
				continue
			}
			d.check(where+"."+name, d.at(properties, name), v, full)
		}
		want := requiredOf(schema)
		for _, name := range want {
			if _, ok := properties[name]; !ok {
				d.t.Errorf("%s: %q is required and not described", where, name)
			}
		}
		if full {
			want = slices.Sorted(maps.Keys(properties))
		}
		if got := slices.Sorted(maps.Keys(object)); !slices.Equal(got, want) {
			d.t.Errorf("%s (full: %t): the members are %v, described %v", where, full, got, want)
		}
	default:
		wrong()
	}
}

func decodeValue(t *testing.T, data []byte) any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%q: %v", data, err)
	}
	return v
}

// fill sets every field of v. With reduced those are left out that the JSON omits
// when empty.
func fill(v reflect.Value, reduced bool) {
	switch v.Type() {
	case reflect.TypeFor[time.Time]():
		v.Set(reflect.ValueOf(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)))
		return
	case reflect.TypeFor[json.RawMessage]():
		v.SetBytes([]byte(`{"n":1}`))
		return
	case reflect.TypeFor[map[string]json.RawMessage]():
		// The outputs of a run: the result of each state.
		result, err := json.Marshal(filled[flowrun.StateResult](reduced))
		if err != nil {
			panic(err)
		}
		v.Set(reflect.ValueOf(map[string]json.RawMessage{"s": result}))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("s")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint64:
		v.SetUint(1)
	case reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), reduced)
	case reflect.Map:
		elem := reflect.New(v.Type().Elem()).Elem()
		fill(elem, reduced)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.ValueOf("s").Convert(v.Type().Key()), elem)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), reduced)
	case reflect.Struct:
		for i := range v.NumField() {
			field := v.Type().Field(i)
			_, options, _ := strings.Cut(field.Tag.Get("json"), ",")
			omitted := strings.Contains(options, "omitempty") || strings.Contains(options, "omitzero")
			if field.IsExported() && !(reduced && omitted) {
				fill(v.Field(i), reduced)
			}
		}
	default:
		panic("fill: " + v.Type().String())
	}
}

func filled[T any](reduced bool) T {
	var v T
	fill(reflect.ValueOf(&v).Elem(), reduced)
	return v
}

// docHost answers with every field set, or with those the JSON may omit left out.
type docHost struct {
	fakeHost
	reduced bool
}

func (h *docHost) Workflows() ([]flowrun.HostedWorkflow, error) {
	return filled[[]flowrun.HostedWorkflow](h.reduced), h.err
}

func (h *docHost) Register(context.Context, []byte) (flowrun.WorkflowRef, bool, error) {
	return filled[flowrun.WorkflowRef](h.reduced), h.created, h.err
}

func (h *docHost) Runs() []flowrun.HostedRun { return filled[[]flowrun.HostedRun](h.reduced) }

func (h *docHost) StartOnce(context.Context, flowrun.StartRequest) (flowrun.HostedRun, bool, error) {
	return filled[flowrun.HostedRun](h.reduced), h.created, h.err
}

func (h *docHost) Inspect(string) (flowrun.RunDetail, error) {
	d := filled[flowrun.RunDetail](h.reduced)
	if h.reduced {
		d.Approval, d.Work = nil, nil
	} else {
		d.Work.Lost = false // A lost step shows no claim.
	}
	return d, h.err
}

func (h *docHost) Today() (flowrun.DayUsage, bool) { return filled[flowrun.DayUsage](h.reduced), true }

func (h *docHost) Offers(string) []flowrun.Offer { return filled[[]flowrun.Offer](h.reduced) }

func (h *docHost) Claim(context.Context, string, uint64, string, time.Duration) (flowrun.Assignment, error) {
	return filled[flowrun.Assignment](h.reduced), h.err
}

func (h *docHost) Renew(context.Context, string, uint64, string, time.Duration) (time.Time, error) {
	return filled[time.Time](h.reduced), h.err
}

func docHandler(host Host) http.Handler {
	return executeHandler(host, testTokens, func() watcher { return fakeWatch{make(chan []string)} })
}

func routePath(rt route) string {
	return strings.NewReplacer("{run_id}", "R", "{step}", "2").Replace(rt.path)
}

// send calls a route as the operator, with a stream that ends at once.
func (d apiDoc) send(h http.Handler, rt route, body any, change ...func(*http.Request)) *httptest.ResponseRecorder {
	d.t.Helper()
	text := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			d.t.Fatal(err)
		}
		text = string(data)
	}
	return call(h, rt.method, routePath(rt), text, append([]func(*http.Request){as(operatorToken), gone}, change...)...)
}

// answer checks an answer against the response its code has in the operation,
// and returns the code as the document has it.
func (d apiDoc) answer(rt route, w *httptest.ResponseRecorder, full bool) string {
	d.t.Helper()
	where := rt.method + " " + rt.path + " " + strconv.Itoa(w.Code)
	responses := d.at(d.operation(rt), "responses")
	code := strconv.Itoa(w.Code)
	if w.Code >= 300 {
		code = "default"
	}
	if responses[code] == nil {
		d.t.Errorf("%s is not described: %s", where, w.Body)
		return code
	}
	response := d.resolve(d.at(responses, code))
	contentType := w.Header().Get("Content-Type")
	content := d.at(response, "content")
	if content[contentType] == nil || len(content) != 1 {
		d.t.Errorf("%s: content type %q, described %v", where, contentType, slices.Collect(maps.Keys(content)))
		return code
	}
	schema := d.at(content, contentType, "schema")
	if contentType == "text/event-stream" {
		if schema["type"] != "string" || !strings.HasPrefix(w.Body.String(), "event: ready\n") {
			d.t.Errorf("%s: %v %s", where, schema, w.Body)
		}
	} else {
		d.check(where+" ", schema, decodeValue(d.t, w.Body.Bytes()), full)
	}
	headers, _ := response["headers"].(jsonObject)
	if _, ok := headers["Location"]; ok != (w.Header().Get("Location") != "") {
		d.t.Errorf("%s: Location %q", where, w.Header().Get("Location"))
	}
	return code
}

func TestOpenAPIRoutes(t *testing.T) {
	d := readDoc(t)
	var described, served []string
	ids := map[string]bool{}
	for path := range d.at(d.root, "paths") {
		for method := range d.at(d.root, "paths", path) {
			if method != "parameters" {
				described = append(described, strings.ToUpper(method)+" "+path)
			}
		}
	}
	for _, rt := range routes {
		served = append(served, rt.method+" "+rt.path)
	}
	slices.Sort(described)
	slices.Sort(served)
	if !slices.Equal(described, served) {
		t.Fatalf("described %v, served %v", described, served)
	}

	for _, rt := range routes {
		name := rt.method + " " + rt.path
		op := d.operation(rt)
		id, _ := op["operationId"].(string)
		if summary, _ := op["summary"].(string); id == "" || ids[id] || summary == "" {
			t.Errorf("%s: operationId %q, summary %q", name, id, summary)
		}
		ids[id] = true

		// The token the route needs, by what the server does.
		h := docHandler(&docHost{})
		security := `[{"clientToken":[]},{"operatorToken":[]}]`
		switch {
		case call(h, rt.method, routePath(rt), "", noToken, gone).Code != 401:
			security = `[]`
		case rt.operator:
			security = `[{"operatorToken":[]}]`
		}
		if got, err := json.Marshal(op["security"]); err != nil || string(got) != security {
			t.Errorf("%s: security %s, want %s", name, got, security)
		}
		if (security == `[]`) != (rt.path == healthPath) {
			t.Errorf("%s: needs no token", name)
		}
		code := call(h, rt.method, routePath(rt), "", gone).Code
		if rt.operator && code != 403 || !rt.operator && (code == 401 || code == 403) {
			t.Errorf("%s with the client's token: %d", name, code)
		}

		successes := []string{"200", "default"}
		if name == "POST /api/v1/workflows" || name == "POST /api/v1/runs" {
			successes = []string{"200", "201", "default"}
		}
		responses := d.at(op, "responses")
		if got := slices.Sorted(maps.Keys(responses)); !slices.Equal(got, successes) {
			t.Errorf("%s: responses %v", name, got)
		}
		if ref := d.at(responses, "default")["$ref"]; ref != "#/components/responses/Error" {
			t.Errorf("%s: default %v", name, ref)
		}

		var parameters, want []string
		item := d.at(d.root, "paths", rt.path)
		for _, list := range []any{item["parameters"], op["parameters"]} {
			list, _ := list.([]any)
			for _, p := range list {
				p, _ := p.(jsonObject)
				p = d.resolve(p)
				kind, _ := d.at(p, "schema")["type"].(string)
				entry, _ := p["in"].(string)
				named, _ := p["name"].(string)
				if p["required"] == true {
					entry += " required"
				}
				parameters = append(parameters, entry+" "+named+" "+kind)
			}
		}
		if strings.Contains(rt.path, "{run_id}") {
			want = append(want, "path required run_id string")
		}
		if strings.Contains(rt.path, "{step}") {
			want = append(want, "path required step integer")
		}
		if rt.path == "/api/v1/offers" {
			want = append(want, "query worker string")
		}
		if !slices.Equal(parameters, want) {
			t.Errorf("%s: parameters %v, want %v", name, parameters, want)
		}
	}

	schemes := d.at(d.root, "components", "securitySchemes")
	if len(schemes) != 2 {
		t.Errorf("%d security schemes", len(schemes))
	}
	for _, name := range []string{"clientToken", "operatorToken"} {
		if s := d.at(schemes, name); s["type"] != "http" || s["scheme"] != "bearer" {
			t.Errorf("%s: %v", name, s)
		}
	}
}

func TestOpenAPIAnswers(t *testing.T) {
	d := readDoc(t)
	for _, rt := range routes {
		var body any
		if schema := d.requestSchema(rt); schema != nil && rt.path != "/api/v1/workflows" {
			body = d.sample(schema)
		} else if schema != nil {
			body = jsonObject{} // The fake host takes any bundle.
		}
		seen := map[string]bool{}
		for _, reduced := range []bool{false, true} {
			for _, created := range []bool{true, false} {
				h := docHandler(&docHost{fakeHost: fakeHost{created: created}, reduced: reduced})
				w := d.send(h, rt, body)
				if w.Code >= 300 {
					t.Errorf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
				}
				seen[d.answer(rt, w, !reduced)] = true
			}
		}

		// The errors: of the host, without a token and with another method.
		failing := docHandler(&docHost{fakeHost: fakeHost{err: flowrun.ErrNoRun}})
		other := rt
		other.method = http.MethodPut
		for _, w := range []*httptest.ResponseRecorder{
			d.send(failing, rt, body),
			d.send(failing, rt, body, noToken),
			d.send(failing, other, body),
		} {
			if w.Code >= 300 {
				seen[d.answer(rt, w, true)] = true
			}
		}
		for code := range d.at(d.operation(rt), "responses") {
			if !seen[code] {
				t.Errorf("%s %s: the described code %s does not occur", rt.method, rt.path, code)
			}
		}
	}
}

// A worker step without a claim has neither worker nor expires.
func TestOpenAPIWorkWithoutAClaim(t *testing.T) {
	d := readDoc(t)
	detail := filled[flowrun.RunDetail](false)
	detail.Work.Worker, detail.Work.Expires, detail.Work.Lost = "", time.Time{}, false
	w := call(docHandler(&fakeHost{detail: detail}), "GET", "/api/v1/runs/R", "")
	run, _ := decodeValue(t, w.Body.Bytes()).(jsonObject)
	d.check("work", d.schema("Work"), run["work"], false)
	d.check("approval", d.schema("Approval"), run["approval"], false)
}

// The schemas have the fields of the Go types, also those no answer sets.
func TestOpenAPITypes(t *testing.T) {
	d := readDoc(t)
	for name, kind := range map[string]reflect.Type{
		"HostedWorkflow": reflect.TypeFor[flowrun.HostedWorkflow](),
		"Run":            reflect.TypeFor[flowrun.HostedRun](),
		"RunDetail":      reflect.TypeFor[RunView](),
		"Approval":       reflect.TypeFor[ApprovalView](),
		"Work":           reflect.TypeFor[WorkView](),
		"Usage":          reflect.TypeFor[flowrun.DayUsage](),
		"Offer":          reflect.TypeFor[flowrun.Offer](),
		"Assignment":     reflect.TypeFor[assignmentView](),
		"Result":         reflect.TypeFor[flowrun.StateResult](),
		"Definition":     reflect.TypeFor[flow.Definition](),
		"State":          reflect.TypeFor[flow.State](),
		"Do":             reflect.TypeFor[flow.Do](),
		"Agent":          reflect.TypeFor[catalog.Agent](),
	} {
		for _, reduced := range []bool{false, true} {
			v := reflect.New(kind).Elem()
			fill(v, reduced)
			data, err := json.Marshal(v.Interface())
			if err != nil {
				t.Fatal(err)
			}
			d.check(name, d.schema(name), decodeValue(t, data), !reduced)
		}
	}
	// The result of an agent step has every member.
	data, err := json.Marshal(filled[model.Answer](false))
	if err != nil {
		t.Fatal(err)
	}
	d.check("Answer", d.schema("Result"), decodeValue(t, data), true)
}

func TestOpenAPIBodies(t *testing.T) {
	d := readDoc(t)
	h := docHandler(&docHost{})
	for _, rt := range routes {
		schema := d.requestSchema(rt)
		if schema != nil && d.at(d.operation(rt), "requestBody")["required"] != true {
			t.Errorf("%s: the body is not required", rt.path)
		}
		if schema != nil && rt.path == "/api/v1/workflows" {
			ref := d.at(d.operation(rt), "requestBody", "content", "application/json", "schema")["$ref"]
			if ref != "#/components/schemas/Bundle" {
				t.Errorf("%s: the body is %v", rt.path, ref)
			}
		}
		switch {
		case rt.method != http.MethodPost:
			if schema != nil {
				t.Errorf("%s %s: a body", rt.method, rt.path)
			}
		case schema == nil:
			if w := d.send(h, rt, jsonObject{}); w.Code != 400 {
				t.Errorf("%s: a body that is not described: %d", rt.path, w.Code)
			}
		case rt.path != "/api/v1/workflows": // The bundle has a test of its own.
			d.body(h, rt, schema, func(v jsonObject) any { return v }, "")
		}
	}
	for _, name := range []string{"Bundle", "Definition", "State", "Do", "Agent"} {
		if d.schema(name)["additionalProperties"] != false {
			t.Errorf("%s allows other members", name)
		}
	}
}

// body checks the object of a schema, which wrap puts into a body of the route.
// of says which object it is, as the error for an unknown field does.
func (d apiDoc) body(h http.Handler, rt route, schema jsonObject, wrap func(jsonObject) any, of string) {
	d.t.Helper()
	where := rt.path + " " + of
	if schema["additionalProperties"] != false {
		d.t.Errorf("%s: allows other members", where)
	}
	full, ok := d.sample(schema).(jsonObject)
	if !ok {
		d.t.Fatalf("%s: no object", where)
	}
	if w := d.send(h, rt, wrap(full)); w.Code >= 300 {
		d.t.Errorf("%s with all fields: %d %s", where, w.Code, w.Body)
	}
	need := requiredOf(schema)
	for _, name := range need {
		if _, ok := full[name]; !ok {
			d.t.Errorf("%s: %q is required and not described", where, name)
		}
	}
	// A field takes any JSON value exactly if its schema restricts nothing.
	for name := range full {
		field := maps.Clone(d.resolve(d.at(schema, "properties", name)))
		delete(field, "description")
		takesAll := true
		for _, value := range []any{nil, true, 1, 1.5, "s", []any{1}, jsonObject{"n": 1}} {
			other := maps.Clone(full)
			other[name] = value
			takesAll = takesAll && d.send(h, rt, wrap(other)).Code < 300
		}
		if takesAll != (len(field) == 0) {
			d.t.Errorf("%s: %s takes any JSON value: %t, described %v", where, name, takesAll, field)
		}
	}
	for name := range full {
		less := maps.Clone(full)
		delete(less, name)
		w := d.send(h, rt, wrap(less))
		if needed := slices.Contains(need, name); needed && w.Code != 400 || !needed && w.Code >= 300 {
			d.t.Errorf("%s without %s (required: %t): %d %s", where, name, needed, w.Code, w.Body)
		}
	}
	more := maps.Clone(full)
	more["no_such_field"] = 1
	w := d.send(h, rt, wrap(more))
	var answer struct{ Error string }
	err := json.Unmarshal(w.Body.Bytes(), &answer)
	_, list, found := strings.Cut(answer.Error, "the fields "+of+"are ")
	names := strings.Split(strings.ReplaceAll(list, " and ", ", "), ", ")
	slices.Sort(names)
	if err != nil || w.Code != 400 || !found || !slices.Equal(names, slices.Sorted(maps.Keys(full))) {
		d.t.Errorf("%s with an unknown field: %d %s, described %v", where, w.Code, w.Body,
			slices.Sorted(maps.Keys(full)))
	}
	properties := d.at(schema, "properties")
	for name := range properties {
		inner := d.resolve(d.at(properties, name))
		if inner["type"] == "object" {
			d.body(h, rt, inner, func(v jsonObject) any {
				outer := maps.Clone(full)
				outer[name] = v
				return wrap(outer)
			}, "of "+name+" ")
		}
	}
}

func TestOpenAPIBundle(t *testing.T) {
	d := readDoc(t)
	unknown := func(name string) bool {
		_, err := catalog.DecodeBundle(strings.NewReader(`{"` + name + `":null}`))
		if err == nil {
			err = errors.New("")
		}
		return strings.Contains(err.Error(), "unknown field")
	}
	if !unknown("no_such_field") {
		t.Fatal("an unknown field is not told")
	}
	properties := d.at(d.schema("Bundle"), "properties")
	for name := range properties {
		if unknown(name) {
			t.Errorf("a bundle has no field %q", name)
		}
	}

	// The fields and their types are those of the object that is decoded.
	ref := func(name string) jsonObject { return jsonObject{"$ref": "#/components/schemas/" + name} }
	var shape func(reflect.Type) jsonObject
	shape = func(kind reflect.Type) jsonObject {
		switch {
		case kind == reflect.TypeFor[json.RawMessage](): // The workflow.
			return ref(reflect.TypeFor[flow.Definition]().Name())
		case kind == reflect.TypeFor[catalog.Agent]():
			return ref(kind.Name())
		case kind.Kind() == reflect.String:
			return jsonObject{"type": "string"}
		case kind.Kind() == reflect.Map:
			return jsonObject{"type": "object", "additionalProperties": shape(kind.Elem())}
		}
		t.Fatalf("a bundle has a field of type %v", kind)
		return nil
	}
	var fields []string
	object := reflect.TypeFor[catalog.BundleObject]()
	for i := range object.NumField() {
		name, _, _ := strings.Cut(object.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
		got := maps.Clone(d.at(properties, name))
		delete(got, "description")
		if want := shape(object.Field(i).Type); !reflect.DeepEqual(got, want) {
			t.Errorf("Bundle.%s: %v, want %v", name, got, want)
		}
	}
	slices.Sort(fields)
	if got := slices.Sorted(maps.Keys(properties)); !slices.Equal(got, fields) {
		t.Errorf("Bundle: described %v, decoded %v", got, fields)
	}

	// Required are the fields without which even a bundle of no agents is
	// refused.
	full := jsonObject{
		"description": "d",
		"workflow": jsonObject{"id": "w", "version": "1", "initial": "a", "states": jsonObject{
			"a": jsonObject{"do": jsonObject{"worker": "x"}, "on": jsonObject{"ok": "b"}},
			"b": jsonObject{"end": true},
		}},
		"agents": jsonObject{},
		"skills": jsonObject{},
	}
	decode := func(bundle jsonObject) error {
		data, err := json.Marshal(bundle)
		if err != nil {
			t.Fatal(err)
		}
		_, err = catalog.DecodeBundle(strings.NewReader(string(data)))
		return err
	}
	if err := decode(full); err != nil {
		t.Fatal(err)
	}
	var needed []string
	for _, name := range fields {
		less := maps.Clone(full)
		delete(less, name)
		if decode(less) != nil {
			needed = append(needed, name)
		}
	}
	if got := requiredOf(d.schema("Bundle")); !slices.Equal(got, needed) {
		t.Errorf("Bundle: required %v, refused without %v", got, needed)
	}
}
