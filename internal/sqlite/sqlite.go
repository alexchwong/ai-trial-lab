// Package sqlite is a minimal cgo binding to the system SQLite library.
// The lab uses one connection per process, serialised by a mutex, which is
// sufficient for a single-user supervisor and keeps the binding small.
package sqlite

/*
#cgo linux LDFLAGS: -lsqlite3 -lm -ldl -lpthread
#cgo darwin LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>
static int ail_bind_text(sqlite3_stmt *s, int i, const char *p, int n) { return sqlite3_bind_text(s, i, p, n, SQLITE_TRANSIENT); }
static int ail_bind_blob(sqlite3_stmt *s, int i, const void *p, int n) { return sqlite3_bind_blob(s, i, p, n, SQLITE_TRANSIENT); }
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

// Row is one result row keyed by column name. Values are int64, float64,
// string, []byte or nil.
type Row map[string]any

// Str returns a column as a string ("" for NULL).
func (r Row) Str(k string) string {
	switch v := r[k].(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

// Int returns a column as int64 (0 for NULL).
func (r Row) Int(k string) int64 {
	switch v := r[k].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

// DB is a serialised SQLite connection.
type DB struct {
	mu   sync.Mutex
	db   *C.sqlite3
	path string
}

// ErrNoRows is returned by QueryRow when nothing matches.
var ErrNoRows = errors.New("sqlite: no rows")

// Open opens or creates a database with WAL, foreign keys and a busy timeout.
func Open(path string) (*DB, error) {
	return openWritable(path, C.SQLITE_OPEN_READWRITE|C.SQLITE_OPEN_CREATE)
}

// OpenExisting opens an existing database without creating a replacement.
func OpenExisting(path string) (*DB, error) {
	return openWritable(path, C.SQLITE_OPEN_READWRITE)
}

func openWritable(path string, flags C.int) (*DB, error) {
	d, err := connect(path, flags)
	if err != nil {
		return nil, err
	}
	for _, p := range []string{"PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL"} {
		if _, err := d.Query(p); err != nil {
			d.Close()
			return nil, err
		}
	}
	row, err := d.QueryRow("PRAGMA synchronous")
	if err != nil {
		d.Close()
		return nil, err
	}
	if row.Int("synchronous") != 2 {
		d.Close()
		return nil, errors.New("sqlite: synchronous FULL was not applied")
	}
	return d, nil
}

// OpenReadOnly inspects an existing database without creating or migrating it.
func OpenReadOnly(path string) (*DB, error) {
	return connect(path, C.SQLITE_OPEN_READONLY)
}

func connect(path string, flags C.int) (*DB, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	var h *C.sqlite3
	rc := C.sqlite3_open_v2(cpath, &h, flags|C.SQLITE_OPEN_FULLMUTEX, nil)
	if rc != C.SQLITE_OK {
		msg := "open failed"
		if h != nil {
			msg = C.GoString(C.sqlite3_errmsg(h))
			C.sqlite3_close_v2(h)
		}
		return nil, fmt.Errorf("sqlite open %s: %s", path, msg)
	}
	C.sqlite3_busy_timeout(h, 5000)
	return &DB{db: h, path: path}, nil
}

// Path returns the database file path.
func (d *DB) Path() string { return d.path }

// Close closes the connection.
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.db != nil {
		C.sqlite3_close_v2(d.db)
		d.db = nil
	}
	return nil
}

// Script runs several statements without parameters.
func (d *DB) Script(sql string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.script(sql)
}

func (d *DB) script(sql string) error {
	if d.db == nil {
		return errors.New("sqlite: closed")
	}
	cs := C.CString(sql)
	defer C.free(unsafe.Pointer(cs))
	var errmsg *C.char
	if rc := C.sqlite3_exec(d.db, cs, nil, nil, &errmsg); rc != C.SQLITE_OK {
		m := C.GoString(errmsg)
		C.sqlite3_free(unsafe.Pointer(errmsg))
		return fmt.Errorf("sqlite: %s", m)
	}
	return nil
}

// Exec runs one statement and returns last insert id and changed rows.
func (d *DB) Exec(sql string, args ...any) (int64, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.exec(sql, args...)
}

// Query runs one statement and returns all rows.
func (d *DB) Query(sql string, args ...any) ([]Row, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.query(sql, args...)
}

// QueryRow returns the first row or ErrNoRows.
func (d *DB) QueryRow(sql string, args ...any) (Row, error) {
	rows, err := d.Query(sql, args...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNoRows
	}
	return rows[0], nil
}

// Tx is a transaction handle valid only inside DB.Tx.
type Tx struct{ d *DB }

// Exec runs a statement inside the transaction.
func (t *Tx) Exec(sql string, args ...any) (int64, int64, error) { return t.d.exec(sql, args...) }

// Query runs a query inside the transaction.
func (t *Tx) Query(sql string, args ...any) ([]Row, error) { return t.d.query(sql, args...) }

// QueryRow returns the first row inside the transaction or ErrNoRows.
func (t *Tx) QueryRow(sql string, args ...any) (Row, error) {
	rows, err := t.d.query(sql, args...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNoRows
	}
	return rows[0], nil
}

// Tx runs fn in an IMMEDIATE transaction; any error rolls back.
func (d *DB) Tx(fn func(*Tx) error) (err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.script("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = d.script("ROLLBACK")
			panic(p)
		}
		if err != nil {
			_ = d.script("ROLLBACK")
			return
		}
		if err = d.script("COMMIT"); err != nil {
			// A failed COMMIT can leave the transaction active. Clear it
			// before releasing the connection to another workflow.
			if rollbackErr := d.script("ROLLBACK"); rollbackErr != nil && C.sqlite3_get_autocommit(d.db) == 0 {
				err = errors.Join(err, rollbackErr)
				C.sqlite3_close_v2(d.db)
				d.db = nil
			}
		}
	}()
	return fn(&Tx{d: d})
}

func (d *DB) prepare(sql string, args []any) (*C.sqlite3_stmt, error) {
	if d.db == nil {
		return nil, errors.New("sqlite: closed")
	}
	cs := C.CString(sql)
	defer C.free(unsafe.Pointer(cs))
	var st *C.sqlite3_stmt
	if rc := C.sqlite3_prepare_v2(d.db, cs, -1, &st, nil); rc != C.SQLITE_OK {
		return nil, fmt.Errorf("sqlite prepare: %s: %s", C.GoString(C.sqlite3_errmsg(d.db)), sql)
	}
	if n := int(C.sqlite3_bind_parameter_count(st)); n != len(args) {
		C.sqlite3_finalize(st)
		return nil, fmt.Errorf("sqlite: statement wants %d args, got %d: %s", n, len(args), sql)
	}
	for i, a := range args {
		idx := C.int(i + 1)
		var rc C.int
		switch v := a.(type) {
		case nil:
			rc = C.sqlite3_bind_null(st, idx)
		case int:
			rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(v))
		case int64:
			rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(v))
		case bool:
			b := 0
			if v {
				b = 1
			}
			rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(b))
		case float64:
			rc = C.sqlite3_bind_double(st, idx, C.double(v))
		case string:
			cv := C.CString(v)
			rc = C.ail_bind_text(st, idx, cv, C.int(len(v)))
			C.free(unsafe.Pointer(cv))
		case []byte:
			if len(v) == 0 {
				rc = C.ail_bind_blob(st, idx, nil, 0)
			} else {
				rc = C.ail_bind_blob(st, idx, unsafe.Pointer(&v[0]), C.int(len(v)))
			}
		default:
			C.sqlite3_finalize(st)
			return nil, fmt.Errorf("sqlite: unsupported arg type %T", a)
		}
		if rc != C.SQLITE_OK {
			C.sqlite3_finalize(st)
			return nil, fmt.Errorf("sqlite bind: %s", C.GoString(C.sqlite3_errmsg(d.db)))
		}
	}
	return st, nil
}

func (d *DB) exec(sql string, args ...any) (int64, int64, error) {
	st, err := d.prepare(sql, args)
	if err != nil {
		return 0, 0, err
	}
	defer C.sqlite3_finalize(st)
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_DONE {
			break
		}
		if rc != C.SQLITE_ROW {
			return 0, 0, fmt.Errorf("sqlite exec: %s", C.GoString(C.sqlite3_errmsg(d.db)))
		}
	}
	return int64(C.sqlite3_last_insert_rowid(d.db)), int64(C.sqlite3_changes(d.db)), nil
}

func (d *DB) query(sql string, args ...any) ([]Row, error) {
	st, err := d.prepare(sql, args)
	if err != nil {
		return nil, err
	}
	defer C.sqlite3_finalize(st)
	var out []Row
	n := int(C.sqlite3_column_count(st))
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_DONE {
			return out, nil
		}
		if rc != C.SQLITE_ROW {
			return nil, fmt.Errorf("sqlite query: %s", C.GoString(C.sqlite3_errmsg(d.db)))
		}
		r := make(Row, n)
		for i := 0; i < n; i++ {
			ci := C.int(i)
			name := C.GoString(C.sqlite3_column_name(st, ci))
			switch C.sqlite3_column_type(st, ci) {
			case C.SQLITE_INTEGER:
				r[name] = int64(C.sqlite3_column_int64(st, ci))
			case C.SQLITE_FLOAT:
				r[name] = float64(C.sqlite3_column_double(st, ci))
			case C.SQLITE_TEXT:
				p := C.sqlite3_column_text(st, ci)
				r[name] = C.GoStringN((*C.char)(unsafe.Pointer(p)), C.sqlite3_column_bytes(st, ci))
			case C.SQLITE_BLOB:
				p := C.sqlite3_column_blob(st, ci)
				r[name] = C.GoBytes(p, C.sqlite3_column_bytes(st, ci))
			default:
				r[name] = nil
			}
		}
		out = append(out, r)
	}
}
