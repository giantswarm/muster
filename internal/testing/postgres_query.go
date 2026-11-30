package testing

import (
	"context"
	"database/sql/driver"
	"encoding/base64"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/giantswarm/muster/v5/internal/api"
)

// runPostgresQuery connects with cfg, runs sql and answers {rows: [{column:
// value}], count, affected} for its statement -- the last one when sql holds
// several, which only works without params. Values are JSON-friendly (see
// jsonValue); affected is the row count of the statement's command tag.
func runPostgresQuery(ctx context.Context, cfg *pgx.ConnConfig, sql string, params []interface{}) (map[string]interface{}, error) {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database %s as %s: %w", cfg.Database, cfg.User, err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var (
		fields []pgconn.FieldDescription
		raw    [][][]byte
		tag    pgconn.CommandTag
	)
	if len(params) == 0 {
		// The simple query protocol: several statements in one, as psql -c
		// runs them, in one transaction.
		results, err := conn.PgConn().Exec(ctx, sql).ReadAll()
		if err != nil {
			return nil, err
		}
		if n := len(results); n > 0 {
			fields, raw, tag = results[n-1].FieldDescriptions, results[n-1].Rows, results[n-1].CommandTag
		}
	} else {
		rows, err := conn.Query(ctx, sql, params...)
		if err != nil {
			return nil, err
		}
		fields = rows.FieldDescriptions()
		for rows.Next() {
			values := rows.RawValues() // valid until the next row: copied
			row := make([][]byte, len(values))
			for i, v := range values {
				if v != nil {
					row[i] = append([]byte{}, v...)
				}
			}
			raw = append(raw, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		tag = rows.CommandTag()
	}

	decoded, err := decodeRows(conn.TypeMap(), fields, raw)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		"rows":           decoded,
		"count":          len(decoded),
		"affected":       tag.RowsAffected(),
	}, nil
}

// decodeRows turns rows of raw values into {column: value} maps with
// JSON-friendly values.
func decodeRows(types *pgtype.Map, fields []pgconn.FieldDescription, raw [][][]byte) ([]interface{}, error) {
	rows := make([]interface{}, 0, len(raw))
	for _, values := range raw {
		row := make(map[string]interface{}, len(fields))
		for i, field := range fields {
			value, err := decodeValue(types, field, values[i])
			if err != nil {
				return nil, fmt.Errorf("failed to decode column %s: %w", field.Name, err)
			}
			row[field.Name] = jsonValue(value)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// decodeValue decodes one raw value by its column's type; a type pgx does not
// know stays its text (or, in binary, its bytes).
func decodeValue(types *pgtype.Map, field pgconn.FieldDescription, src []byte) (interface{}, error) {
	if src == nil {
		return nil, nil
	}
	if t, ok := types.TypeForOID(field.DataTypeOID); ok {
		return t.Codec.DecodeValue(types, field.DataTypeOID, field.Format, src)
	}
	if field.Format == pgtype.TextFormatCode {
		return string(src), nil
	}
	return src, nil
}

// jsonValue makes a decoded value JSON-friendly: integers as int64, floats
// and numerics as numbers (NaN and the infinities as strings), times as
// RFC 3339 in UTC, bytea as base64, a uuid in its usual form, json and arrays
// with their elements converted, anything else as its text.
func jsonValue(v interface{}) interface{} {
	switch x := v.(type) {
	case nil, bool, string:
		return x
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case uint32:
		return int64(x)
	case float32:
		return floatValue(float64(x))
	case float64:
		return floatValue(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	case [16]byte:
		return fmt.Sprintf("%x-%x-%x-%x-%x", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16])
	case pgtype.Numeric:
		return pgNumericValue(x)
	case pgtype.InfinityModifier:
		return x.String()
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, e := range x {
			out[k] = jsonValue(e)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, e := range x {
			out[i] = jsonValue(e)
		}
		return out
	case driver.Valuer:
		if value, err := x.Value(); err == nil {
			return jsonValue(value)
		}
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}

// floatValue is f, or its text when JSON has no number for it.
func floatValue(f float64) interface{} {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return f
}

// pgNumericValue is a numeric as an int64 when it is a whole number that fits,
// as a float64 otherwise, and NaN or an infinity as its text.
func pgNumericValue(n pgtype.Numeric) interface{} {
	switch {
	case !n.Valid:
		return nil
	case n.NaN:
		return "NaN"
	case n.InfinityModifier != pgtype.Finite:
		return n.InfinityModifier.String()
	}
	if n.Exp >= 0 {
		if i, err := n.Int64Value(); err == nil && i.Valid {
			return i.Int64
		}
	}
	f, err := n.Float64Value()
	if err != nil {
		return fmt.Sprint(n)
	}
	return floatValue(f.Float64)
}
