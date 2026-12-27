package tmdbsuggest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
)

// fakeTMDB answers each search path with canned JSON and records the
// queries it was asked.
type fakeTMDB struct {
	mu      sync.Mutex
	answers map[string]func(query string) string // by path
	fail    map[string]bool
	asked   map[string][]string
}

func (f *fakeTMDB) Get(_ context.Context, path string, params url.Values, dst any) error {
	q := params.Get("query")
	f.mu.Lock()
	if f.asked == nil {
		f.asked = map[string][]string{}
	}
	f.asked[path] = append(f.asked[path], q)
	f.mu.Unlock()
	if f.fail[path] {
		return errors.New("tmdb is down")
	}
	body := `{"results":[]}`
	if a := f.answers[path]; a != nil {
		body = a(q)
	}
	return json.Unmarshal([]byte(body), dst)
}

func always(body string) func(string) string { return func(string) string { return body } }

func TestSearchPeople_GroupNameFallsBackToSurname(t *testing.T) {
	tmdb := &fakeTMDB{answers: map[string]func(string) string{
		"/search/person": func(q string) string {
			if q == "Coen" {
				return `{"results":[{"id":1223,"name":"Joel Coen"},{"id":1224,"name":"Ethan Coen"}]}`
			}
			return `{"results":[]}`
		},
	}}

	people, err := SearchPeople(context.Background(), tmdb, "the Coen Brothers")
	if err != nil {
		t.Fatal(err)
	}
	if len(people) != 2 || people[0].Name != "Joel Coen" || people[1].Name != "Ethan Coen" {
		t.Errorf("people %+v", people)
	}
	if q := tmdb.asked["/search/person"]; len(q) != 2 || q[0] != "the Coen Brothers" || q[1] != "Coen" {
		t.Errorf("queries %q", q)
	}

	// A query with no group word, or nothing but group words, is searched once.
	for _, q := range []string{"zzyzx", "the brothers"} {
		tmdb.asked = nil
		if people, err := SearchPeople(context.Background(), tmdb, q); err != nil || len(people) != 0 {
			t.Errorf("%q: people %+v, err %v", q, people, err)
		}
		if got := tmdb.asked["/search/person"]; len(got) != 1 {
			t.Errorf("%q: queries %q", q, got)
		}
	}
}

func TestSearchPeople_FoundAtOnceIsNotSearchedAgain(t *testing.T) {
	tmdb := &fakeTMDB{answers: map[string]func(string) string{
		"/search/person": always(`{"results":[{"id":1,"name":"The Wachowski Sisters","profile_path":"/p.jpg","known_for_department":"Directing"}]}`),
	}}
	people, err := SearchPeople(context.Background(), tmdb, "the Wachowski sisters")
	if err != nil || len(people) != 1 {
		t.Fatalf("people %+v, err %v", people, err)
	}
	if people[0].ProfilePath != "/p.jpg" || people[0].KnownForDepartment != "Directing" {
		t.Errorf("person %+v", people[0])
	}
	if got := tmdb.asked["/search/person"]; len(got) != 1 {
		t.Errorf("queries %q", got)
	}
}

func suggest(t *testing.T, o Options, query string) (int, suggestBody) {
	t.Helper()
	mux := http.NewServeMux()
	Register(humago.New(mux, huma.DefaultConfig("test", "1")), o)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/discover/suggest?q="+url.QueryEscape(query), nil))
	var body suggestBody
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, body
}

func everything() *fakeTMDB {
	return &fakeTMDB{answers: map[string]func(string) string{
		"/search/person":     always(`{"results":[{"id":1,"name":"Ridley Scott","profile_path":"/rs.jpg","known_for_department":"Directing"}]}`),
		"/search/collection": always(`{"results":[{"id":2,"name":"Alien Collection","poster_path":"/ac.jpg"}]}`),
		"/search/keyword":    always(`{"results":[{"id":3,"name":"alien"}]}`),
		"/search/company":    always(`{"results":[{"id":4,"name":"Scott Free","logo_path":"/sf.png"}]}`),
	}}
}

func TestSuggest_AllKinds(t *testing.T) {
	code, body := suggest(t, Options{TMDB: everything(), Kinds: []Kind{People, Collections, Keywords, Companies}}, " alien ")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	want := suggestBody{
		People:      []suggestRef{{ID: 1, Name: "Ridley Scott", ImagePath: "/rs.jpg", Detail: "Directing"}},
		Collections: []suggestRef{{ID: 2, Name: "Alien Collection", ImagePath: "/ac.jpg"}},
		Keywords:    []suggestRef{{ID: 3, Name: "alien"}},
		Companies:   []suggestRef{{ID: 4, Name: "Scott Free", ImagePath: "/sf.png"}},
	}
	for name, pair := range map[string][2][]suggestRef{
		"people": {body.People, want.People}, "collections": {body.Collections, want.Collections},
		"keywords": {body.Keywords, want.Keywords}, "companies": {body.Companies, want.Companies},
	} {
		if len(pair[0]) != 1 || pair[0][0] != pair[1][0] {
			t.Errorf("%s: got %+v, want %+v", name, pair[0], pair[1])
		}
	}
}

func TestSuggest_KindNotOfferedIsNeitherLookedUpNorNull(t *testing.T) {
	tmdb := everything()
	mux := http.NewServeMux()
	Register(humago.New(mux, huma.DefaultConfig("test", "1")), Options{TMDB: tmdb, Kinds: []Kind{People, Keywords, Companies}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/discover/suggest?q=alien", nil))

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["collections"]) != "[]" {
		t.Errorf("collections = %s, want []", raw["collections"])
	}
	if len(tmdb.asked["/search/collection"]) != 0 {
		t.Errorf("collections were looked up: %q", tmdb.asked["/search/collection"])
	}
	if len(tmdb.asked["/search/person"]) != 1 {
		t.Errorf("people lookups: %q", tmdb.asked["/search/person"])
	}
}

func TestSuggest_OneKindFailingLeavesTheRest(t *testing.T) {
	tmdb := everything()
	tmdb.fail = map[string]bool{"/search/keyword": true}
	code, body := suggest(t, Options{TMDB: tmdb, Kinds: []Kind{People, Collections, Keywords, Companies}}, "alien")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if len(body.Keywords) != 0 || len(body.People) != 1 || len(body.Companies) != 1 {
		t.Errorf("body %+v", body)
	}
}

func TestSuggest_AtMostPerKindEach(t *testing.T) {
	many := `{"results":[`
	for i := 1; i <= PerKind+3; i++ {
		if i > 1 {
			many += ","
		}
		many += `{"id":` + string(rune('0'+i)) + `,"name":"k"}`
	}
	many += `]}`
	tmdb := &fakeTMDB{answers: map[string]func(string) string{"/search/keyword": always(many)}}
	_, body := suggest(t, Options{TMDB: tmdb, Kinds: []Kind{Keywords}}, "k")
	if len(body.Keywords) != PerKind {
		t.Errorf("keywords: %d, want %d", len(body.Keywords), PerKind)
	}
}

func TestSuggest_EmptyQueryAsksNothing(t *testing.T) {
	tmdb := everything()
	code, body := suggest(t, Options{TMDB: tmdb, Kinds: []Kind{People}}, "   ")
	if code != http.StatusOK || len(body.People) != 0 || len(tmdb.asked) != 0 {
		t.Errorf("status %d, body %+v, asked %v", code, body, tmdb.asked)
	}
}

func TestSuggest_NoTMDB(t *testing.T) {
	if code, _ := suggest(t, Options{Kinds: []Kind{People}}, "alien"); code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", code)
	}
}
