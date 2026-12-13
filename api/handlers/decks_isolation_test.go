package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gigliofr/mana-wise/api/middleware"
	"github.com/gigliofr/mana-wise/domain"
)

// Un utente non deve leggere né modificare il mazzo privato di un altro,
// nemmeno conoscendone l'ID: ogni rotta /decks/{id}/... risponde 4xx e il
// mazzo resta intatto. Un mazzo pubblico resta invece leggibile.
func TestDeckIsolationBetweenUsers(t *testing.T) {
	deck := &domain.Deck{
		ID: "d-priv", UserID: "owner", Name: "Privato", Format: "modern", Version: 2,
		Cards:   []domain.DeckCard{{CardName: "Island", Quantity: 20}},
		History: []domain.DeckVersion{{V: 1, Snapshot: []domain.DeckCard{{CardName: "Forest", Quantity: 20}}}},
	}
	repo := &legalityMockDeckRepo{deck: deck}
	h := NewDeckHandler(repo, nil, &legalityMockCardRepo{byName: map[string]*domain.Card{}, byID: map[string]*domain.Card{}}, nil, nil, nil)

	r := chi.NewRouter()
	r.Get("/decks/{id}", h.Get)
	r.Get("/decks/{id}/summary", h.Summary)
	r.Get("/decks/{id}/price", h.Price)
	r.Get("/decks/{id}/budget", h.Budget)
	r.Get("/decks/{id}/analysis", h.Analysis)
	r.Get("/decks/{id}/synergies", h.Synergies)
	r.Post("/decks/{id}/sideboard/suggest", h.SideboardSuggest)
	r.Post("/decks/{id}/simulate", h.Simulate)
	r.Get("/decks/{id}/history", h.History)
	r.Post("/decks/{id}/restore/{version}", h.Restore)
	r.Get("/decks/{id}/legality", h.Legality)
	r.Put("/decks/{id}", h.Update)
	r.Delete("/decks/{id}", h.Delete)
	r.Get("/users/me/collection/gaps/{deck_id}", h.CollectionGaps)

	call := func(user, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), middleware.ContextKeyUserID, user))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	paths := []struct{ method, path, body string }{
		{http.MethodGet, "/decks/d-priv", ""},
		{http.MethodGet, "/decks/d-priv/summary", ""},
		{http.MethodGet, "/decks/d-priv/price", ""},
		{http.MethodGet, "/decks/d-priv/budget", ""},
		{http.MethodGet, "/decks/d-priv/analysis", ""},
		{http.MethodGet, "/decks/d-priv/synergies", ""},
		{http.MethodPost, "/decks/d-priv/sideboard/suggest", "{}"},
		{http.MethodPost, "/decks/d-priv/simulate", "{}"},
		{http.MethodGet, "/decks/d-priv/history", ""},
		{http.MethodPost, "/decks/d-priv/restore/1", ""},
		{http.MethodGet, "/decks/d-priv/legality", ""},
		{http.MethodPut, "/decks/d-priv", `{"name":"Rubato","format":"modern","cards":[{"card_name":"Mountain","quantity":20}]}`},
		{http.MethodDelete, "/decks/d-priv", ""},
		{http.MethodGet, "/users/me/collection/gaps/d-priv", ""},
	}
	for _, c := range paths {
		if w := call("intruder", c.method, c.path, c.body); w.Code < 400 {
			t.Errorf("%s %s da un altro utente: %d, atteso 4xx", c.method, c.path, w.Code)
		}
	}
	if repo.deck != deck || deck.Name != "Privato" || deck.Version != 2 || deck.Cards[0].CardName != "Island" {
		t.Errorf("mazzo alterato: %+v", repo.deck)
	}

	// Il proprietario lo legge; un mazzo reso pubblico è leggibile da altri
	// ma non modificabile.
	if w := call("owner", http.MethodGet, "/decks/d-priv", ""); w.Code != http.StatusOK {
		t.Errorf("GET del proprio mazzo: %d", w.Code)
	}
	deck.IsPublic = true
	if w := call("intruder", http.MethodGet, "/decks/d-priv", ""); w.Code != http.StatusOK {
		t.Errorf("GET di un mazzo pubblico: %d", w.Code)
	}
	for _, c := range paths[9:13] {
		if c.method == http.MethodGet {
			continue
		}
		if w := call("intruder", c.method, c.path, c.body); w.Code < 400 {
			t.Errorf("%s %s su un mazzo pubblico altrui: %d, atteso 4xx", c.method, c.path, w.Code)
		}
	}
	if deck.Name != "Privato" || deck.Version != 2 {
		t.Errorf("mazzo pubblico alterato: %+v", deck)
	}
}
