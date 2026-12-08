// Package mysql implements persistence on MySQL 8.4: opening the pool with
// enforced connection settings, embedded goose migrations, the encrypted
// Telegram session store, the update-state store, the document queue and
// the single-instance lock.
//
// It deliberately does not import gotd: its types are plain Go, and the
// Telegram adapter (internal/telegram) maps them to gotd's interfaces. It is
// the only package that imports a SQL driver.
package mysql
