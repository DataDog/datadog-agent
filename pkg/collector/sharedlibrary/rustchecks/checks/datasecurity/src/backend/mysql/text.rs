// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Converts mysql cells to text for scanning, and names the scanned column types.

use mysql::consts::ColumnType::*;
use mysql::{Column, Value};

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
