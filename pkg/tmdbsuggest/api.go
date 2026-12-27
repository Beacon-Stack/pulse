package tmdbsuggest

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
)

// Kind is one sort of thing a search can suggest.
type Kind string

const (
	People      Kind = "people"
	Collections Kind = "collections"
	Keywords    Kind = "keywords"
	Companies   Kind = "companies"
)

// PerKind is how many of each kind a search suggests.
const PerKind = 6

// Options wires the endpoint to an app.
type Options struct {
	// TMDB is the app's TMDB client; nil when the app has no TMDB key, and
	// the endpoint then answers 503.
	TMDB Getter
	// Kinds are the kinds the app can show a list for. A kind left out is
	// never looked up and comes back empty.
	Kinds []Kind
}

// API types have their own names: huma names schemas after Go types, and
// the apps that mount this have types of their own for Discover.

type suggestRef struct {
	ID        int    `json:"id"                   doc:"TMDB ID"`
	Name      string `json:"name"                 doc:"Name"`
	ImagePath string `json:"image_path,omitempty" doc:"TMDB image path, if it has one"`
	Detail    string `json:"detail,omitempty"     doc:"What a person is known for"`
}

type suggestBody struct {
	People      []suggestRef `json:"people"      doc:"Matching people"`
	Collections []suggestRef `json:"collections" doc:"Matching movie collections"`
	Keywords    []suggestRef `json:"keywords"    doc:"Matching keywords"`
	Companies   []suggestRef `json:"companies"   doc:"Matching production companies"`
}

type suggestInput struct {
	Query string `query:"q" maxLength:"200" doc:"Text to match"`
}

func firstN[T any](items []T, n int) []T {
	if len(items) > n {
		return items[:n]
	}
	return items
}

// Register adds GET /api/v1/discover/suggest to api.
func Register(api huma.API, o Options) {
	offers := map[Kind]bool{}
	for _, k := range o.Kinds {
		offers[k] = true
	}

	huma.Register(api, huma.Operation{
		OperationID: "discover-suggest",
		Method:      http.MethodGet,
		Path:        "/api/v1/discover/suggest",
		Summary:     "Find people, collections, keywords and studios by name",
		Description: "A kind that TMDB fails to answer for comes back empty rather than failing the request, and so does a kind this app has no list for.",
		Tags:        []string{"Discover"},
	}, func(ctx context.Context, input *suggestInput) (*struct{ Body *suggestBody }, error) {
		if o.TMDB == nil {
			return nil, huma.NewError(http.StatusServiceUnavailable, "TMDB is not configured")
		}
		body := &suggestBody{
			People:      []suggestRef{},
			Collections: []suggestRef{},
			Keywords:    []suggestRef{},
			Companies:   []suggestRef{},
		}
		q := strings.TrimSpace(input.Query)
		if q == "" {
			return &struct{ Body *suggestBody }{Body: body}, nil
		}

		// Each lookup fills its own field, so they need no lock.
		var wg sync.WaitGroup
		if offers[People] {
			wg.Go(func() {
				people, err := SearchPeople(ctx, o.TMDB, q)
				if err != nil {
					return
				}
				for _, p := range firstN(people, PerKind) {
					body.People = append(body.People, suggestRef{ID: p.ID, Name: p.Name, ImagePath: p.ProfilePath, Detail: p.KnownForDepartment})
				}
			})
		}
		if offers[Collections] {
			wg.Go(func() {
				collections, err := SearchCollections(ctx, o.TMDB, q)
				if err != nil {
					return
				}
				for _, c := range firstN(collections, PerKind) {
					body.Collections = append(body.Collections, suggestRef{ID: c.ID, Name: c.Name, ImagePath: c.PosterPath})
				}
			})
		}
		if offers[Keywords] {
			wg.Go(func() {
				keywords, err := SearchKeywords(ctx, o.TMDB, q)
				if err != nil {
					return
				}
				for _, k := range firstN(keywords, PerKind) {
					body.Keywords = append(body.Keywords, suggestRef{ID: k.ID, Name: k.Name})
				}
			})
		}
		if offers[Companies] {
			wg.Go(func() {
				companies, err := SearchCompanies(ctx, o.TMDB, q)
				if err != nil {
					return
				}
				for _, c := range firstN(companies, PerKind) {
					body.Companies = append(body.Companies, suggestRef{ID: c.ID, Name: c.Name, ImagePath: c.LogoPath})
				}
			})
		}
		wg.Wait()
		return &struct{ Body *suggestBody }{Body: body}, nil
	})
}
