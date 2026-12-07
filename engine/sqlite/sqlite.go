// Package sqlite links the SQLite driver the engine opens an app's [db] url
// with, as database/sql registers it ("sqlite"): import it blank where the
// program has no SQLite driver of its own,
//
//	import _ "github.com/vuka-lang/web/v2/engine/sqlite"
//
// A program that links one already (go.laravel.com/db/sqlite, say) imports
// nothing: the engine opens its SQLite files through that one.
package sqlite

import _ "github.com/glebarez/go-sqlite"
