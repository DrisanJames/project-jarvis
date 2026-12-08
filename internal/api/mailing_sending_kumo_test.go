package api

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// Colo 2 refuses "<pfx>-general-pool" as an egress name (2026-12-08); the test path must inject a per-IP name.
func TestKumoTestVMTA(t *testing.T) {
	cases := []struct {
		name string
		rows *sqlmock.Rows
		err  error
		want string
	}{
		{"per-IP hostname -> first label", sqlmock.NewRows([]string{"hostname"}).AddRow("mta-hty-01.mail.em.holytoledo.net"), nil, "mta-hty-01"},
		{"reused nx address keeps the pool", sqlmock.NewRows([]string{"hostname"}).AddRow("spare-148.colo2"), nil, ""},
		{"no live IP keeps the pool", nil, sql.ErrNoRows, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			q := mock.ExpectQuery("SELECT ia.hostname FROM mailing_ip_addresses").WithArgs("hty-general-pool")
			if c.err != nil {
				q.WillReturnError(c.err)
			} else {
				q.WillReturnRows(c.rows)
			}
			svc := &MailingService{db: db}
			if got := svc.kumoTestVMTA(context.Background(), "hty-general-pool"); got != c.want {
				t.Errorf("got %q want %q", got, c.want)
			}
		})
	}
}
