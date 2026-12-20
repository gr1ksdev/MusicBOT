package music

import (
	"strings"
	"time"
	"unicode"
)

// Text search runs on the FallenAPI/OneGrab /api/search (YouTube) when
// configured. The API returns up to 10 results in its own order, but
// the first one is often a cover, a live version or a different singer
// with a similar name — accepting it blindly is what played the wrong
// songs. So results are scored against the query and the best one
// wins; when nothing matches the query at all, the caller falls back
// to the TypeTube reserve instead of playing an unrelated track.

// searchPenaltyTerms are version markers penalized when the query does
// not ask for them (normalized form: lowercase, no accents).
var searchPenaltyTerms = []struct {
	term    string
	penalty float64
}{
	{"karaoke", 10},
	{"cover", 8},
	{"slowed", 8},
	{"nightcore", 8},
	{"sped up", 8},
	{"ao vivo", 6},
	{"live", 6},
	{"remix", 6},
	{"letra", 6},
	{"lyrics", 6},
	{"instrumental", 6},
	{"8d audio", 6},
	{"bass boosted", 6},
	{"reaction", 10},
	{"react", 10},
	{"tutorial", 10},
}

// searchStopwords carry no identity for matching ("Henrique e Juliano"
// should match on the names, not on "e").
var searchStopwords = map[string]bool{
	"de": true, "da": true, "do": true, "das": true, "dos": true,
	"e": true, "o": true, "a": true, "os": true, "as": true,
	"um": true, "uma": true, "em": true, "no": true, "na": true,
	"the": true, "of": true, "feat": true, "ft": true,
}

// pickSearchResult scores results against query and returns the index
// and score of the best one. ok is false when no result shares any
// query word (or penalties bury every match): no confident pick.
func pickSearchResult(query string, tracks []FallenTrack) (best int, bestScore float64, ok bool) {
	tokens := queryTokens(query)
	if len(tokens) == 0 || len(tracks) == 0 {
		return 0, 0, false
	}
	phrase := strings.Join(tokens, " ")
	best = -1
	for i, tr := range tracks {
		score, matched := scoreSearchResult(phrase, tokens, tr)
		if matched == 0 {
			continue
		}
		// Small position bonus: ties keep the API's own order.
		score += float64(len(tracks)-i) * 0.1
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	if best < 0 || bestScore <= 0 {
		return 0, 0, false
	}
	return best, bestScore, true
}

func scoreSearchResult(phrase string, tokens []string, tr FallenTrack) (score float64, matched int) {
	title := normalizeSearchText(tr.Title)
	channel := normalizeSearchText(tr.Artist)
	titleTokens := tokenSet(title)
	channelTokens := tokenSet(channel)

	for _, tok := range tokens {
		inTitle := titleTokens[tok]
		inChannel := channelTokens[tok]
		if inTitle || inChannel {
			matched++
			score += 4
		}
		if inTitle {
			score += 2
		}
		if inChannel {
			score += 2
		}
	}
	if matched == len(tokens) {
		score += 8 // every query word present somewhere
	}
	// The whole query as a phrase is the strongest signal.
	switch {
	case strings.Contains(title, phrase):
		score += 10
	case strings.Contains(channel, phrase):
		score += 6
	case strings.Contains(title+" "+channel, phrase):
		score += 4
	}

	haystack := title + " " + channel
	for _, p := range searchPenaltyTerms {
		if strings.Contains(haystack, p.term) && !strings.Contains(phrase, p.term) {
			score -= p.penalty
		}
	}
	// Absurd durations are usually compilations, loops or snippets.
	if tr.Duration > 15*time.Minute {
		score -= 5
	}
	if tr.Duration > 0 && tr.Duration < 30*time.Second {
		score -= 5
	}
	return score, matched
}

func queryTokens(query string) []string {
	var tokens []string
	seen := map[string]bool{}
	for _, tok := range strings.Fields(normalizeSearchText(query)) {
		if searchStopwords[tok] || seen[tok] {
			continue
		}
		seen[tok] = true
		tokens = append(tokens, tok)
	}
	return tokens
}

func tokenSet(normalized string) map[string]bool {
	set := map[string]bool{}
	for _, tok := range strings.Fields(normalized) {
		set[tok] = true
	}
	return set
}

// normalizeSearchText lowercases, strips accents and turns every
// non-alphanumeric rune into a space, so "Karaokê — Ao Vivo!" and
// "karaoke ao vivo" compare equal.
func normalizeSearchText(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		r = stripAccent(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func stripAccent(r rune) rune {
	switch r {
	case 'à', 'á', 'â', 'ã', 'ä', 'å':
		return 'a'
	case 'è', 'é', 'ê', 'ë':
		return 'e'
	case 'ì', 'í', 'î', 'ï':
		return 'i'
	case 'ò', 'ó', 'ô', 'õ', 'ö':
		return 'o'
	case 'ù', 'ú', 'û', 'ü':
		return 'u'
	case 'ç':
		return 'c'
	case 'ñ':
		return 'n'
	case 'ý', 'ÿ':
		return 'y'
	}
	return r
}
