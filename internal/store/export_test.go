package store

import (
	"context"
	"database/sql"
)

// OpenSQLiteWith is OpenSQLite through another database/sql driver, one that
// counts what the store does.
func OpenSQLiteWith(driver, path string) (*SQL, error) {
	db, err := sql.Open(driver, NewSQLiteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &SQL{db: db}
	if err := s.init(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
