// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Converts mysql cells to text for scanning, and names the scanned column types.

use mysql_async::consts::ColumnType::*;
use mysql_async::{Column, Value};

/// SQL type name of a scannable column, from its wire type; `None` for unsupported types.
/// Binary strings and blobs share the wire types of character strings and are read the same way.
pub(super) fn data_type(column: &Column) -> Option<&'static str> {
    // Every wire type is listed, so a new one fails to compile until it is classified.
    let name = match column.column_type() {
        MYSQL_TYPE_TINY => "tinyint",
        MYSQL_TYPE_SHORT => "smallint",
        MYSQL_TYPE_INT24 => "mediumint",
        MYSQL_TYPE_LONG => "int",
        MYSQL_TYPE_LONGLONG => "bigint",
        MYSQL_TYPE_FLOAT => "float",
        MYSQL_TYPE_DOUBLE => "double",
        MYSQL_TYPE_JSON => "json",
        MYSQL_TYPE_VARCHAR | MYSQL_TYPE_VAR_STRING => "varchar",
        // ENUM and SET columns usually arrive as MYSQL_TYPE_STRING; both are scanned as char.
        MYSQL_TYPE_STRING | MYSQL_TYPE_ENUM | MYSQL_TYPE_SET => "char",
        MYSQL_TYPE_TINY_BLOB | MYSQL_TYPE_MEDIUM_BLOB | MYSQL_TYPE_LONG_BLOB | MYSQL_TYPE_BLOB => {
            "text"
        }
        // Real column types we do not scan.
        MYSQL_TYPE_NEWDECIMAL
        | MYSQL_TYPE_TIMESTAMP
        | MYSQL_TYPE_DATE
        | MYSQL_TYPE_TIME
        | MYSQL_TYPE_DATETIME
        | MYSQL_TYPE_YEAR
        | MYSQL_TYPE_BIT
        | MYSQL_TYPE_GEOMETRY
        | MYSQL_TYPE_VECTOR => return None,
        // Never reported for a table column.
        MYSQL_TYPE_DECIMAL
        | MYSQL_TYPE_NULL
        | MYSQL_TYPE_NEWDATE
        | MYSQL_TYPE_TIMESTAMP2
        | MYSQL_TYPE_DATETIME2
        | MYSQL_TYPE_TIME2
        | MYSQL_TYPE_TYPED_ARRAY
        | MYSQL_TYPE_UNKNOWN => return None,
    };
    Some(name)
}

/// Reads a binary-protocol value as text (`None` when the value is NULL).
pub(super) fn cell(value: &Value) -> Option<String> {
    let text = match *value {
        Value::NULL => return None,
        // Invalid UTF-8 is replaced.
        Value::Bytes(ref bytes) => String::from_utf8_lossy(bytes).into_owned(),
        Value::Int(v) => v.to_string(),
        Value::UInt(v) => v.to_string(),
        Value::Float(v) => v.to_string(),
        Value::Double(v) => v.to_string(),
        // Only temporal columns return these, and they are not scanned.
        Value::Date(..) | Value::Time(..) => return None,
    };
    Some(text)
}

#[cfg(test)]
mod tests {
    use mysql_async::consts::{ColumnFlags, ColumnType};

    use super::*;

    const UTF8MB4: u16 = 255;
    const BINARY: u16 = 63;

    fn column(ty: ColumnType, character_set: u16) -> Column {
        Column::new(ty)
            .with_name(b"c")
            .with_character_set(character_set)
    }

    /// Asserts the data type reported for `column` and the text read from `value`.
    fn expect(column: Column, value: Value, expected_type: &str, expected_text: &str) {
        assert_eq!(
            (data_type(&column), cell(&value)),
            (Some(expected_type), Some(expected_text.to_string())),
            "{:?}",
            column.column_type()
        );
    }

    #[test]
    fn reads_strings_by_wire_type() {
        let bytes = |s: &[u8]| Value::Bytes(s.to_vec());
        let cases = [
            (MYSQL_TYPE_VAR_STRING, "varchar"),
            (MYSQL_TYPE_VARCHAR, "varchar"),
            (MYSQL_TYPE_STRING, "char"),
            (MYSQL_TYPE_ENUM, "char"),
            (MYSQL_TYPE_SET, "char"),
            (MYSQL_TYPE_TINY_BLOB, "text"),
            (MYSQL_TYPE_BLOB, "text"),
            (MYSQL_TYPE_MEDIUM_BLOB, "text"),
            (MYSQL_TYPE_LONG_BLOB, "text"),
        ];
        for (ty, data_type) in cases {
            expect(column(ty, UTF8MB4), bytes(b"owner_1"), data_type, "owner_1");
            // Binary strings and blobs: invalid UTF-8 is replaced.
            expect(column(ty, BINARY), bytes(b"\xffa"), data_type, "\u{fffd}a");
        }
        // `enum` and `set` as the server sends them: strings with a flag.
        for flag in [ColumnFlags::ENUM_FLAG, ColumnFlags::SET_FLAG] {
            let column = column(MYSQL_TYPE_STRING, UTF8MB4).with_flags(flag);
            expect(column, bytes(b"gold"), "char", "gold");
        }
    }

    #[test]
    fn reads_numeric_and_json_types() {
        let cases = [
            (MYSQL_TYPE_TINY, Value::Int(-1), "tinyint", "-1"),
            (MYSQL_TYPE_SHORT, Value::Int(300), "smallint", "300"),
            (MYSQL_TYPE_INT24, Value::Int(70000), "mediumint", "70000"),
            (MYSQL_TYPE_LONG, Value::Int(7), "int", "7"),
            (
                MYSQL_TYPE_LONGLONG,
                Value::UInt(u64::MAX),
                "bigint",
                "18446744073709551615",
            ),
            (MYSQL_TYPE_FLOAT, Value::Float(1.5), "float", "1.5"),
            (MYSQL_TYPE_DOUBLE, Value::Double(-0.25), "double", "-0.25"),
            (
                MYSQL_TYPE_JSON,
                Value::Bytes(br#"{"email":"a@b.io"}"#.to_vec()),
                "json",
                r#"{"email":"a@b.io"}"#,
            ),
        ];
        for (ty, value, data_type, text) in cases {
            expect(column(ty, BINARY), value, data_type, text);
        }
    }

    #[test]
    fn skips_unsupported_types() {
        for ty in [
            MYSQL_TYPE_DECIMAL,
            MYSQL_TYPE_NEWDECIMAL,
            MYSQL_TYPE_NULL,
            MYSQL_TYPE_YEAR,
            MYSQL_TYPE_DATE,
            MYSQL_TYPE_NEWDATE,
            MYSQL_TYPE_TIME,
            MYSQL_TYPE_TIME2,
            MYSQL_TYPE_DATETIME,
            MYSQL_TYPE_DATETIME2,
            MYSQL_TYPE_TIMESTAMP,
            MYSQL_TYPE_TIMESTAMP2,
            MYSQL_TYPE_BIT,
            MYSQL_TYPE_GEOMETRY,
            MYSQL_TYPE_TYPED_ARRAY,
            MYSQL_TYPE_VECTOR,
            MYSQL_TYPE_UNKNOWN,
        ] {
            assert_eq!(data_type(&column(ty, BINARY)), None, "{ty:?}");
        }
    }

    #[test]
    fn nulls_have_no_text() {
        assert_eq!(cell(&Value::NULL), None);
    }
}
