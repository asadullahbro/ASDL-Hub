// Package hubbackup makes encrypted copies of the whole Hub, keeps them on nodes, and puts one back on a new server.
//
// A backup is one file: a gzipped tar, encrypted with age (https://age-encryption.org) to a recovery key the Hub shows
// once and never stores. So neither the nodes that keep the files nor the Hub itself can open them. Inside are the
// database, the settings and keys in .env, and the WireGuard configuration that lets nodes find the Hub again.
package hubbackup
