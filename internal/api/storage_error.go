package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net"

	"github.com/aws/smithy-go"
	"github.com/go-sql-driver/mysql"
)

func (MariaStore) StorageBackend() string { return "mariadb" }

func storageBackend(store Store) string {
	if named, ok := store.(interface{ StorageBackend() string }); ok {
		switch backend := named.StorageBackend(); backend {
		case "mariadb", "r2":
			return backend
		}
	}
	return "unknown"
}

// Only emit fixed labels. Driver messages and service error codes can contain
// connection details, object keys or parts of a stored measurement.
func storageCause(err error) string {
	network, _ := errors.AsType[net.Error](err)
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	var maria *mysql.MySQLError
	var service smithy.APIError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), network != nil && network.Timeout():
		return "timeout"
	case network != nil, errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone):
		return "connection"
	case errors.As(err, &syntax), errors.As(err, &mismatch):
		return "invalid_data"
	case errors.As(err, &maria), errors.As(err, &service):
		return "backend"
	default:
		return "unknown"
	}
}
