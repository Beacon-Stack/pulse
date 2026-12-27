// Package tmdbsuggest finds what a Discover search can lead to besides a
// title: people, collections, keywords and studios, by name. TMDB answers
// these the same way for movies and for TV, so Prism and Pilot share the
// lookups and the endpoint that serves them.
package tmdbsuggest

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// Getter makes a GET request to the TMDB API and decodes the JSON answer
// into dst. Each app's TMDB client is one, so these lookups go through its
// API key, rate limit and cache.
type Getter interface {
	Get(ctx context.Context, path string, params url.Values, dst any) error
}

// Person is a result of TMDB's person search.
type Person struct {
	ID                 int
	Name               string
	ProfilePath        string
	KnownForDepartment string
}

// Collection is a movie collection (franchise) found by name.
type Collection struct {
	ID         int
	Name       string
	PosterPath string
}

// Keyword is a TMDB keyword ("heist", "time travel").
type Keyword struct {
	ID   int
	Name string
}

// Company is a production company.
type Company struct {
	ID       int
	Name     string
	LogoPath string
}

// SearchPeople searches TMDB for people by name. TMDB lists people one at a
// time, so a name for several of them ("Coen brothers") matches nobody; such
// a query is searched again by the surname alone, which finds each of them.
func SearchPeople(ctx context.Context, g Getter, query string) ([]Person, error) {
	results, err := searchPeople(ctx, g, query)
	if err != nil || len(results) > 0 {
		return results, err
	}
	surname := stripGroupWords(query)
	if surname == "" || surname == strings.TrimSpace(query) {
		return results, nil
	}
	return searchPeople(ctx, g, surname)
}

// groupWords are the words that turn a surname into a name for several people.
var groupWords = map[string]bool{
	"the": true, "brothers": true, "brother": true, "bros": true,
	"sisters": true, "sister": true, "siblings": true, "twins": true,
}

// stripGroupWords drops the group words from a query: "the Coen brothers"
// becomes "Coen".
func stripGroupWords(query string) string {
	var kept []string
	for _, w := range strings.Fields(query) {
		if !groupWords[strings.ToLower(strings.Trim(w, ".,"))] {
			kept = append(kept, w)
		}
	}
	return strings.Join(kept, " ")
}

func byName(query string) url.Values {
	params := url.Values{}
	params.Set("query", query)
	return params
}

func searchPeople(ctx context.Context, g Getter, query string) ([]Person, error) {
	var envelope struct {
		Results []struct {
			ID                 int    `json:"id"`
			Name               string `json:"name"`
			ProfilePath        string `json:"profile_path"`
			KnownForDepartment string `json:"known_for_department"`
		} `json:"results"`
	}
	if err := g.Get(ctx, "/search/person", byName(query), &envelope); err != nil {
		return nil, fmt.Errorf("tmdb search people: %w", err)
	}
	out := make([]Person, 0, len(envelope.Results))
	for _, r := range envelope.Results {
		out = append(out, Person{ID: r.ID, Name: r.Name, ProfilePath: r.ProfilePath, KnownForDepartment: r.KnownForDepartment})
	}
	return out, nil
}

// SearchCollections searches TMDB for movie collections by name.
func SearchCollections(ctx context.Context, g Getter, query string) ([]Collection, error) {
	var envelope struct {
		Results []struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			PosterPath string `json:"poster_path"`
		} `json:"results"`
	}
	if err := g.Get(ctx, "/search/collection", byName(query), &envelope); err != nil {
		return nil, fmt.Errorf("tmdb search collections: %w", err)
	}
	out := make([]Collection, 0, len(envelope.Results))
	for _, r := range envelope.Results {
		out = append(out, Collection{ID: r.ID, Name: r.Name, PosterPath: r.PosterPath})
	}
	return out, nil
}

// SearchKeywords searches TMDB keywords by name.
func SearchKeywords(ctx context.Context, g Getter, query string) ([]Keyword, error) {
	var envelope struct {
		Results []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"results"`
	}
	if err := g.Get(ctx, "/search/keyword", byName(query), &envelope); err != nil {
		return nil, fmt.Errorf("tmdb search keywords: %w", err)
	}
	out := make([]Keyword, 0, len(envelope.Results))
	for _, r := range envelope.Results {
		out = append(out, Keyword{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

// SearchCompanies searches TMDB production companies by name.
func SearchCompanies(ctx context.Context, g Getter, query string) ([]Company, error) {
	var envelope struct {
		Results []struct {
			ID       int    `json:"id"`
			Name     string `json:"name"`
			LogoPath string `json:"logo_path"`
		} `json:"results"`
	}
	if err := g.Get(ctx, "/search/company", byName(query), &envelope); err != nil {
		return nil, fmt.Errorf("tmdb search companies: %w", err)
	}
	out := make([]Company, 0, len(envelope.Results))
	for _, r := range envelope.Results {
		out = append(out, Company{ID: r.ID, Name: r.Name, LogoPath: r.LogoPath})
	}
	return out, nil
}
