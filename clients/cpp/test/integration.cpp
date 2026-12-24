#include "soldierdb.hpp"

// The release build defines NDEBUG, which would turn every assert into nothing.
#undef NDEBUG
#include <cassert>
#include <cstdio>
#include <string>

int main(int argc, char** argv) {
    const std::string path = argc > 1 ? argv[1] : "soldierdb-cpp-test.db";
    std::remove(path.c_str());

    {
        auto db = soldierdb::Database::open(path);
        db.exec("CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, active BOOLEAN)");
        auto insert = db.exec("INSERT INTO users VALUES (1, 'Ada', TRUE), (2, 'Grace', FALSE)");
        assert(insert.rows_affected() == 2);
        auto result = db.exec("SELECT id, name, active FROM users ORDER BY id");
        assert(result.columns().size() == 3);
        assert(result.rows().size() == 2);
        assert(result.value(0, "NAME")->as_text() == "Ada");
        assert(result.get(1, 0)->as_i64() == 2);
        assert(!result.get(1, 2)->as_bool());

        bool failed = false;
        try { db.exec("SELECT * FROM missing"); }
        catch (const soldierdb::Error&) { failed = true; }
        assert(failed);
    }

    auto reopened = soldierdb::Database::open(path);
    auto durable = reopened.exec("SELECT COUNT(*) FROM users");
    assert(durable.get(0, 0)->as_i64() == 2);

    reopened.exec("CREATE TABLE docs (id INTEGER PRIMARY KEY, embedding VECTOR(3) NOT NULL)");
    reopened.exec("INSERT INTO docs VALUES (1, VECTOR(1, 0, 0)), (2, VECTOR(0, 1, 0))");
    auto nearest = reopened.exec("SELECT id, embedding FROM docs ORDER BY cosine_distance(embedding, VECTOR(1, 0, 0)) LIMIT 1");
    assert(nearest.get(0, 0)->as_i64() == 1);
    assert(nearest.get(0, 1)->as_vector().size() == 3);
    assert(nearest.get(0, 1)->as_vector()[0] == 1.0F);

    using soldierdb::Value;
    const std::string evil("x'); DROP TABLE users; --\0tail", 30);
    auto insert = reopened.prepare("INSERT INTO users VALUES (?, ?, ?)");
    assert(insert.param_count() == 3);
    for (int id = 10; id < 13; ++id) insert.exec({Value(id), Value(evil), Value(true)});
    insert.bind(1, Value(13)).bind(2, Value("Lin")).bind(3, Value()).exec();
    auto found = reopened.exec("SELECT id, name FROM users WHERE name = $1 ORDER BY id", {Value(evil)});
    assert(found.rows().size() == 3);
    assert(found.get(0, 1)->as_text() == evil);
    auto same = reopened.exec("SELECT id FROM docs ORDER BY EUCLIDEAN_DISTANCE(embedding, ?) LIMIT 1",
        {Value(std::vector<float>{0.0F, 1.0F, 0.0F})});
    assert(same.get(0, 0)->as_i64() == 2);
    bool rejected = false;
    try { insert.exec({Value(1)}); }
    catch (const soldierdb::Error&) { rejected = true; }
    assert(rejected);

    {
        auto other = reopened.session();
        other.exec("BEGIN; DELETE FROM users");
        assert(reopened.exec("SELECT COUNT(*) FROM users").get(0, 0)->as_i64() == 6);
    }
    assert(reopened.exec("SELECT COUNT(*) FROM users").get(0, 0)->as_i64() == 6);
    assert(!soldierdb::version().empty());
    std::remove(path.c_str());
}
