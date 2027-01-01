package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
)

type PhotoSearchBeginConnector struct {
	Db      *sql.DB
	Start   func()
	Release chan struct{}
	Query   func(context.Context, string)
}

func (c PhotoSearchBeginConnector) Driver() driver.Driver { return c.Db.Driver() }

func (c PhotoSearchBeginConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	ready := make(chan photoSearchDriverConn)
	rawErr := make(chan error, 1)
	released, finished := make(chan struct{}), make(chan struct{})
	// Keep Raw active until the wrapping pool returns the connection. The
	// underlying connection is valid only for the duration of this callback.
	go func() {
		defer close(finished)
		rawErr <- conn.Raw(func(raw any) error {
			conn, ok := raw.(photoSearchDriverConn)
			if !ok {
				return errors.New("photo search connection lacks required driver interfaces")
			}
			ready <- conn
			<-released
			return nil
		})
	}()
	var raw photoSearchDriverConn
	select {
	case raw = <-ready:
	case err := <-rawErr:
		<-finished
		return nil, errors.Join(err, conn.Close())
	}
	return photoSearchBeginConn{
		photoSearchDriverConn: raw, start: c.Start, release: c.Release, query: c.Query,
		close: func() error {
			close(released)
			<-finished
			return errors.Join(<-rawErr, conn.Close())
		},
	}, nil
}

type photoSearchDriverConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
}

type photoSearchBeginConn struct {
	photoSearchDriverConn

	start   func()
	release chan struct{}
	close   func() error
	query   func(context.Context, string)
}

func (c photoSearchBeginConn) Close() error { return c.close() }

func (c photoSearchBeginConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.query != nil {
		c.query(ctx, query)
	}
	return c.photoSearchDriverConn.QueryContext(ctx, query, args)
}

func (c photoSearchBeginConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.start()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.release:
		return c.photoSearchDriverConn.BeginTx(ctx, opts)
	}
}
