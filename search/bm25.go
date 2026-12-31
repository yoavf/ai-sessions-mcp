// Package search provides BM25-based full-text search and indexing for AI assistant sessions.
package search

import (
	"math"
	"unicode"
	"unicode/utf8"
)

// BM25 parameters (standard values)
const (
	k1 = 1.5  // Term frequency saturation
	b  = 0.75 // Length normalization
)

// BM25Scorer calculates relevance scores using the BM25 algorithm
type BM25Scorer struct {
	avgDocLength float64
	totalDocs    int
}

// NewBM25Scorer creates a new BM25 scorer with corpus statistics
func NewBM25Scorer(avgDocLength float64, totalDocs int) *BM25Scorer {
	return &BM25Scorer{
		avgDocLength: avgDocLength,
		totalDocs:    totalDocs,
	}
}

// Score calculates BM25 score for a document given query terms
// termFreqs: map of term -> frequency in document
// docLength: total number of terms in document
// docFreqs: map of term -> number of documents containing term
func (s *BM25Scorer) Score(queryTerms []string, termFreqs map[string]int, docLength int, docFreqs map[string]int) float64 {
	score := 0.0

	for _, term := range queryTerms {
		tf := float64(termFreqs[term])
		if tf == 0 {
			continue
		}

		df := float64(docFreqs[term])
		if df == 0 {
			continue
		}

		// IDF calculation: log((N - df + 0.5) / (df + 0.5))
		idf := math.Log((float64(s.totalDocs) - df + 0.5) / (df + 0.5))

		// TF normalization with length penalty
		tfNorm := (tf * (k1 + 1)) / (tf + k1*(1-b+b*float64(docLength)/s.avgDocLength))

		score += idf * tfNorm
	}

	return score
}

// Tokenize converts text to normalized tokens for indexing/searching
func Tokenize(text string) []string {
	var tokens []string
	forEachToken(text, func(token []byte) {
		tokens = append(tokens, string(token))
	})
	return tokens
}

// countTerms returns the frequency of each term in text and the total number of
// tokens, without building the list of tokens.
func countTerms(text string) (map[string]int, int) {
	counts := make(map[string]*int)
	total := 0
	forEachToken(text, func(token []byte) {
		total++
		if count, ok := counts[string(token)]; ok {
			*count++
			return
		}
		one := 1
		counts[string(token)] = &one
	})
	freqs := make(map[string]int, len(counts))
	for term, count := range counts {
		freqs[term] = *count
	}
	return freqs, total
}

// forEachToken calls fn with each token of text. The slice is reused.
func forEachToken(text string, fn func(token []byte)) {
	var token []byte
	flush := func() {
		// Skip very short tokens (stopwords handled implicitly)
		if len(token) > 1 {
			fn(token)
		}
		token = token[:0]
	}
	for _, r := range text {
		r = unicode.ToLower(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			token = utf8.AppendRune(token, r)
		} else {
			flush()
		}
	}
	flush()
}

// TermFrequency counts occurrences of each term in tokens
func TermFrequency(tokens []string) map[string]int {
	freqs := make(map[string]int)
	for _, token := range tokens {
		freqs[token]++
	}
	return freqs
}
