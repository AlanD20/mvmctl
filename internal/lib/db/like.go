package db

import "strings"

var likeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// LikePrefix returns a literal prefix pattern for SQLite LIKE expressions using ESCAPE '!'.
func LikePrefix(prefix string) string {
	return likeEscaper.Replace(prefix) + "%"
}
