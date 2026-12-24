#pragma once

#include <cstdint>
#include <stdexcept>
#include <string>
#include <utility>
#include <vector>

extern "C" {
#include "libsoldierdb.h"
}

namespace soldierdb {

enum class ValueType { Null = 0, Integer = 1, Real = 2, Text = 3, Boolean = 4, Vector = 5 };

class Error : public std::runtime_error {
public:
    explicit Error(std::string message) : std::runtime_error(message), message_(std::move(message)) {}

    const std::string& message() const noexcept { return message_; }

private:
    std::string message_;
};

class Value {
public:
    Value() = default;
    explicit Value(std::int64_t value) : type_(ValueType::Integer), integer_(value) {}
    explicit Value(double value) : type_(ValueType::Real), real_(value) {}
    explicit Value(int value) : Value(static_cast<std::int64_t>(value)) {}
    explicit Value(const char* value) : Value(std::string(value)) {}
    explicit Value(std::string value) : type_(ValueType::Text), text_(std::move(value)) {}
    explicit Value(bool value) : type_(ValueType::Boolean), boolean_(value) {}
    explicit Value(std::vector<float> value) : type_(ValueType::Vector), vector_(std::move(value)) {}

    ValueType type() const noexcept { return type_; }
    bool is_null() const noexcept { return type_ == ValueType::Null; }
    std::int64_t as_i64() const;
    double as_f64() const;
    bool as_bool() const;
    const std::string& as_text() const;
    const std::vector<float>& as_vector() const;
    std::string to_string() const;

private:
    ValueType type_ = ValueType::Null;
    std::int64_t integer_ = 0;
    double real_ = 0.0;
    bool boolean_ = false;
    std::string text_;
    std::vector<float> vector_;
};

class Result {
public:
    const std::vector<std::string>& columns() const noexcept { return columns_; }
    const std::vector<std::vector<Value>>& rows() const noexcept { return rows_; }
    std::size_t rows_affected() const noexcept { return rows_affected_; }
    const std::string& message() const noexcept { return message_; }
    bool empty() const noexcept { return rows_.empty(); }
    const Value* get(std::size_t row, std::size_t column) const noexcept;
    std::size_t column_index(const std::string& name) const noexcept;
    const Value* value(std::size_t row, const std::string& column) const noexcept;

private:
    static Result take(std::uint64_t handle);
    friend class Database;
    friend class Statement;
    std::vector<std::string> columns_;
    std::vector<std::vector<Value>> rows_;
    std::size_t rows_affected_ = 0;
    std::string message_;
};

// A prepared statement. Values are passed as data and never parsed as SQL. It must
// not outlive its Database.
class Statement {
public:
    Statement() = default;
    ~Statement();

    Statement(const Statement&) = delete;
    Statement& operator=(const Statement&) = delete;
    Statement(Statement&& other) noexcept : handle_(std::exchange(other.handle_, 0)) {}
    Statement& operator=(Statement&& other) noexcept;

    int param_count() const;
    // Sets a parameter, counted from 1. It keeps its value between calls of exec.
    Statement& bind(int index, const Value& value);
    Result exec() const;
    // Binds all parameters in order and runs the statement.
    Result exec(const std::vector<Value>& params);

private:
    friend class Database;
    explicit Statement(std::uint64_t handle) : handle_(handle) {}
    std::uint64_t handle_ = 0;
};

// The version of the native library, such as "0.2.0".
std::string version();

class Database {
public:
    static Database open(const std::string& path);

    Database() = default;
    explicit Database(std::uint64_t handle) : handle_(handle) {}
    ~Database();

    Database(const Database&) = delete;
    Database& operator=(const Database&) = delete;
    Database(Database&& other) noexcept : handle_(std::exchange(other.handle_, 0)) {}
    Database& operator=(Database&& other) noexcept;

    Result exec(const std::string& sql) const;
    // Runs one statement with values for its parameters, ? or $1, $2 and so on.
    Result exec(const std::string& sql, const std::vector<Value>& params) const;
    Statement prepare(const std::string& sql) const;
    // Another connection to the same database with its own transaction. It must be
    // destroyed before this one.
    Database session() const;
    explicit operator bool() const noexcept { return handle_ != 0; }

private:
    std::uint64_t handle_ = 0;
};

} // namespace soldierdb
