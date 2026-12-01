// Every generated method, called once: it must send its operation's method, address and arguments.
// testdata/operations.json (written by the generator) lists each operation of both APIs with a made-up value
// for every argument.

package metricsensei

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

type opArg struct {
	Key    string `json:"key"`
	Wire   string `json:"wire"`
	Where  string `json:"where"`
	Sample any    `json:"sample"`
}

type opEntry struct {
	Name      string  `json:"name"`
	Tool      string  `json:"tool"`
	Method    string  `json:"method"`
	Path      string  `json:"path"`
	TakesKey  bool    `json:"takesKey"`
	NoContent bool    `json:"noContent"`
	Args      []opArg `json:"args"`
	Iterator  string  `json:"iterator"`
	ListKey   *string `json:"listKey"`
}

func loadOperations(t *testing.T) map[string][]opEntry {
	t.Helper()
	raw, err := os.ReadFile("testdata/operations.json")
	if err != nil {
		t.Fatal(err)
	}
	var ops map[string][]opEntry
	if err := json.Unmarshal(raw, &ops); err != nil {
		t.Fatal(err)
	}
	return ops
}

func clientFor(t *testing.T, api string, f *fake) any {
	t.Helper()
	o := f.options(Options{Token: "msst_test", Client: "acme"})
	var client any
	var err error
	if api == "admin" {
		client, err = NewAdminClient(o)
	} else {
		client, err = NewGatewayClient(o)
	}
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func paramsOf(e opEntry, skip string) Params {
	params := Params{}
	for _, a := range e.Args {
		if a.Wire != skip {
			params[a.Key] = a.Sample
		}
	}
	return params
}

func call(client any, name string, params Params) (*Response, error) {
	out := reflect.ValueOf(client).MethodByName(name).Call([]reflect.Value{
		reflect.ValueOf(context.Background()), reflect.ValueOf(params)})
	answer, _ := out[0].Interface().(*Response)
	err, _ := out[1].Interface().(error)
	return answer, err
}

func same(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestEveryMethodSendsItsOperation(t *testing.T) {
	for api, entries := range loadOperations(t) {
		for _, e := range entries {
			f := &fake{}
			if e.NoContent {
				f.reply(204, nil)
			}
			client := clientFor(t, api, f)
			base := reflect.ValueOf(client).Elem().FieldByName("baseClient").FieldByName("BaseURL").String()
			if _, err := call(client, e.Name, paramsOf(e, "")); err != nil {
				t.Fatalf("%s: %v", e.Name, err)
			}
			if len(f.sent) != 1 {
				t.Fatalf("%s: sent %d", e.Name, len(f.sent))
			}
			s := f.sent[0]
			if e.Tool != "" {
				want := map[string]any{}
				for _, a := range e.Args {
					want[a.Wire] = a.Sample
				}
				if s.Method != "POST" || s.URL != base+"/tools/"+e.Tool || !same(s.JSON(), want) {
					t.Fatalf("%s: %s %s %s", e.Name, s.Method, s.URL, s.Body)
				}
				continue
			}
			path := e.Path
			for _, a := range e.Args {
				if a.Where == "path" {
					path = strings.Replace(path, "{"+a.Wire+"}", fmt.Sprint(a.Sample), 1)
				}
			}
			if s.Method != e.Method || s.URL != base+path {
				t.Fatalf("%s: %s %s, want %s %s", e.Name, s.Method, s.URL, e.Method, base+path)
			}
			query := map[string]string{}
			for _, a := range e.Args {
				switch a.Where {
				case "query":
					query[a.Wire] = text(a.Sample)
				case "header":
					if s.Header.Get(a.Wire) != text(a.Sample) {
						t.Fatalf("%s: header %s", e.Name, a.Wire)
					}
				}
			}
			got := map[string]string{}
			for name := range s.Query {
				got[name] = s.Query.Get(name)
			}
			if !same(got, query) {
				t.Fatalf("%s: query %v, want %v", e.Name, got, query)
			}
			var whole, extra *opArg
			fields := map[string]any{}
			for i, a := range e.Args {
				switch a.Where {
				case "body_whole":
					whole = &e.Args[i]
				case "body_extra":
					extra = &e.Args[i]
				case "body":
					fields[a.Wire] = a.Sample
				}
			}
			switch {
			case whole != nil:
				if !same(s.JSON(), whole.Sample) {
					t.Fatalf("%s: body %s", e.Name, s.Body)
				}
			case extra != nil || len(fields) > 0:
				want := map[string]any{}
				if extra != nil {
					for k, v := range extra.Sample.(map[string]any) {
						want[k] = v
					}
				}
				for k, v := range fields {
					want[k] = v
				}
				if !same(s.JSON(), want) {
					t.Fatalf("%s: body %s, want %v", e.Name, s.Body, want)
				}
			case len(s.Body) > 0:
				t.Fatalf("%s: unexpected body %s", e.Name, s.Body)
			}
			if (s.Header.Get(IdempotencyHeader) != "") != e.TakesKey {
				t.Fatalf("%s: idempotency key", e.Name)
			}
		}
	}
}

func TestEveryListHasAnIteratorThatFollowsTheCursor(t *testing.T) {
	for api, entries := range loadOperations(t) {
		for _, e := range entries {
			if e.Iterator == "" {
				continue
			}
			key := "items"
			if e.ListKey != nil && *e.ListKey != "" {
				key = *e.ListKey
			}
			f := &fake{}
			f.reply(200, map[string]any{key: []any{1, 2}, "next_cursor": "next-page", "has_more": true})
			f.reply(200, map[string]any{key: []any{3}, "next_cursor": nil, "has_more": false})
			client := clientFor(t, api, f)
			out := reflect.ValueOf(client).MethodByName(e.Iterator).Call([]reflect.Value{
				reflect.ValueOf(context.Background()), reflect.ValueOf(paramsOf(e, "cursor"))})
			var found []any
			for item, err := range out[0].Interface().(iter.Seq2[any, error]) {
				if err != nil {
					t.Fatalf("%s: %v", e.Iterator, err)
				}
				found = append(found, item)
			}
			if !same(found, []any{1, 2, 3}) || len(f.sent) != 2 {
				t.Fatalf("%s: %v", e.Iterator, found)
			}
			cursor := f.sent[1].Query.Get("cursor")
			if e.Tool != "" {
				cursor, _ = f.sent[1].JSON().(map[string]any)["cursor"].(string)
			}
			if cursor != "next-page" {
				t.Fatalf("%s: cursor %q", e.Iterator, cursor)
			}
		}
	}
}

func TestNoMethodIsMissingFromTheList(t *testing.T) {
	shared := map[string]bool{"Call": true, "Paginate": true, "WaitForJob": true, "JobResult": true, "CallTool": true}
	for api, entries := range loadOperations(t) {
		var known, have []string
		for _, e := range entries {
			known = append(known, e.Name)
			if e.Iterator != "" {
				known = append(known, e.Iterator)
			}
		}
		kind := reflect.TypeOf(clientFor(t, api, &fake{}))
		for i := range kind.NumMethod() {
			if name := kind.Method(i).Name; !shared[name] {
				have = append(have, name)
			}
		}
		sort.Strings(known)
		sort.Strings(have)
		if !same(known, have) {
			t.Fatalf("%s: methods %v, listed %v", api, have, known)
		}
	}
}

func TestWaitForJobPollsTheStatusAddress(t *testing.T) {
	f := &fake{}
	f.reply(200, map[string]any{"job": map[string]any{"id": "j1", "status": "running", "status_url": "https://api.metricsensei.com/jobs/j1", "result_url": "/jobs/j1/result"}})
	f.reply(200, map[string]any{"job": map[string]any{"status": "done"}})
	f.reply(200, map[string]any{"rows": []any{1}})
	client := clientFor(t, "admin", f).(*AdminClient)
	ctx := context.Background()
	started, _ := client.Call(ctx, Spec{Method: "POST", Path: "/start"}, nil)
	job, err := client.WaitForJob(ctx, started, WaitOptions{})
	if err != nil || job.Status() != "done" {
		t.Fatal(err, job)
	}
	result, err := client.JobResult(ctx, job)
	if err != nil || string(result.Body) != `{"rows":[1]}` {
		t.Fatal(err)
	}
	if _, err := client.getURL(ctx, "https://elsewhere.example.com/x"); err == nil {
		t.Fatal("the token was sent to another host")
	}
}

func TestRetriesAfterNoAnswerThenGivesUp(t *testing.T) {
	f := &fake{}
	f.fail()
	f.fail()
	f.fail()
	_, err := clientFor(t, "admin", f).(*AdminClient).Call(context.Background(), Spec{Method: "GET", Path: "/x"}, nil)
	var connection *ConnectionError
	if !reflect.TypeOf(err).AssignableTo(reflect.TypeOf(connection)) || len(f.sent) != 3 || len(f.waits) != 2 {
		t.Fatal(err, len(f.sent), f.waits)
	}
}

// A PATCH may add to what is there, so one that may have run (5xx, no answer) is never sent again without an
// Idempotency-Key; a 429 says nothing was done, so that one is.
func TestAPatchWithoutAKeyIsSentAgainOnlyAfterARateLimit(t *testing.T) {
	ctx := context.Background()
	patch := Spec{Method: "PATCH", Path: "/me/profile"}
	f := &fake{}
	admin := clientFor(t, "admin", f).(*AdminClient)
	f.reply(503, map[string]any{"error": map[string]any{"code": "service_unavailable", "message": "x", "retryable": true}})
	if _, err := admin.Call(ctx, patch, nil); err == nil || len(f.sent) != 1 {
		t.Fatal(err, len(f.sent))
	}
	f.fail()
	if _, err := admin.Call(ctx, patch, nil); err == nil || len(f.sent) != 2 {
		t.Fatal(err, len(f.sent))
	}
	f.reply(429, map[string]any{"error": map[string]any{"code": "rate_limited", "message": "x", "retryable": true}})
	if _, err := admin.Call(ctx, patch, nil); err != nil || len(f.sent) != 4 {
		t.Fatal(err, len(f.sent))
	}
	f.reply(503, map[string]any{"error": map[string]any{"code": "service_unavailable", "message": "x", "retryable": true}})
	keyed := Spec{Method: "PATCH", Path: "/me/profile", TakesKey: true}
	if _, err := admin.Call(ctx, keyed, nil); err != nil || len(f.sent) != 6 {
		t.Fatal(err, len(f.sent))
	}
}
