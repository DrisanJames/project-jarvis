package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-chi/chi/v5"
)

// POST /offer-center/offers: category + advertiser are optional. Given, they are
// written; absent, the INSERT binds NULL for both (the columns stay NULL exactly
// as before the fields existed).
func TestHandleCreateOffer_CategoryAdvertiser(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		wantCat, wantAdv interface{}
	}{
		{"given", `{"name":"Globe Life","brand_name":"Globe","category":"life_insurance","advertiser":"Globe Life"}`, "life_insurance", "Globe Life"},
		{"absent", `{"name":"Globe Life","brand_name":"Globe"}`, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			args := make([]driver.Value, 23)
			for i := range args {
				args[i] = sqlmock.AnyArg()
			}
			args[21], args[22] = eqArg{tc.wantCat}, eqArg{tc.wantAdv}
			mock.ExpectExec(`INSERT INTO mailing_offers[\s\S]*category, advertiser\)[\s\S]*\$22,\$23\)`).
				WithArgs(args...).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery(`SELECT .* FROM mailing_offers WHERE id = \$1`).WillReturnError(sql.ErrConnDone)
			h := &OfferCenterHandlers{db: db}
			w := httptest.NewRecorder()
			h.HandleCreateOffer(w, httptest.NewRequest(http.MethodPost, "/offer-center/offers", strings.NewReader(tc.body)))
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("insert args: %v", err)
			}
		})
	}
}

// PUT /offer-center/offers/{id}: a present field is SET ("" -> NULL); an absent
// one is not in the UPDATE at all.
func TestHandleUpdateOffer_CategoryAdvertiser(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
		notWant    []string
	}{
		{"both", `{"category":"medicare","advertiser":"eHealth"}`, []string{"category = $1", "advertiser = $2"}, nil},
		{"absent", `{"name":"x"}`, []string{"name = $1"}, []string{"category", "advertiser"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, actual string) error {
				set := actual[:strings.Index(actual, " WHERE id")]
				for _, w := range tc.want {
					if !strings.Contains(set, w) {
						t.Errorf("UPDATE lacks %q: %s", w, set)
					}
				}
				for _, nw := range tc.notWant {
					if strings.Contains(set, nw) {
						t.Errorf("UPDATE must not touch %q when absent: %s", nw, set)
					}
				}
				return nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery(`UPDATE mailing_offers`).WillReturnError(sql.ErrNoRows)
			h := &OfferCenterHandlers{db: db}
			req := httptest.NewRequest(http.MethodPut, "/offer-center/offers/abc", strings.NewReader(tc.body))
			rc := chi.NewRouteContext()
			rc.URLParams.Add("id", "abc")
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rc))
			w := httptest.NewRecorder()
			h.HandleUpdateOffer(w, req)
			if w.Code != http.StatusNotFound {
				t.Fatalf("status %d", w.Code)
			}
		})
	}
}

type eqArg struct{ v interface{} }

func (e eqArg) Match(v driver.Value) bool {
	if e.v == nil {
		return v == nil
	}
	return v == e.v
}
