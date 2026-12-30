//go:build !unix

package analysis

// cacheReadFlags specifies extra os.OpenFile flags used when reading cache
// entries on non-Unix platforms.
const cacheReadFlags = 0
