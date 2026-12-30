package storetest

import (
	"context"

	"github.com/jackc/pgx/v5"
)

type RenditionQueryStart func(context.Context, *pgx.Conn, pgx.TraceQueryStartData)

func (trace RenditionQueryStart) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace(ctx, conn, data)
	return ctx
}

func (RenditionQueryStart) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
