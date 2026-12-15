// Package pgtest gives a test a Postgres database of its own on the server
// MUSTER_TEST_POSTGRES_DSN names, the variable CI and the scenario runner
// set, and skips the test without one. The database and its logins are
// dropped when the test ends. Test processes that share the server take
// turns, each holding it from its first database to its end.
package pgtest
