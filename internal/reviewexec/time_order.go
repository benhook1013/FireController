package reviewexec

import "strings"

// subMillisecondOrderSQL returns an ORDER BY key for the fraction of a stored
// UTC RFC3339Nano time (".123456789Z"), padded to nine digits. SQLite's
// julianday keeps only milliseconds, so ordering by julianday alone ties two
// times in the same millisecond; add this key after it to order them fully.
// A time without a fraction sorts as ".000000000".
func subMillisecondOrderSQL(column string) string {
	return strings.ReplaceAll(`substr(CASE WHEN instr(@,'.')>0 AND substr(@,-1)='Z' THEN substr(@,instr(@,'.')+1,length(@)-instr(@,'.')-1) ELSE '' END||'000000000',1,9)`, "@", column)
}
