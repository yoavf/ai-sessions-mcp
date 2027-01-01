package search

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/yoavf/ai-sessions-mcp/adapters"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema.sql
var schemaSQL string

// Cache manages the search index and session cache
type Cache struct {
	db *sql.DB
}

// NewCache creates a new search cache with SQLite backend
func NewCache(dbPath string) (*Cache, error) {
	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, fmt.Errorf("failed to create cache directory: %w", err)
	}

	// Wait for locks held by other servers. Set here, it applies to every
	// connection that is opened and before anything else is run on it.
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	if err := prepareDatabase(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Cache{db: db}, nil
}

// schemaVersion is stored in the database once it is up to date. Increase it
// whenever setUpSchema changes. Versions up to 1.7.0 left it at 0.
const schemaVersion = 2

// prepareTimeout limits how long a server waits to start while others are
// using the database.
const prepareTimeout = 30 * time.Second

// prepareDatabase brings the database up to date. SQLite does not wait for
// every kind of lock, so it tries again while other servers are in the way.
func prepareDatabase(db *sql.DB) error {
	deadline := time.Now().Add(prepareTimeout)
	for {
		err := tryPrepareDatabase(db)
		var sqliteErr *sqlite.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != sqlite3.SQLITE_BUSY || time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// tryPrepareDatabase only writes if something has to change: another server can
// hold the write lock for a long time while it indexes a large session, which
// must not keep this one from starting.
func tryPrepareDatabase(db *sql.DB) error {
	// WAL mode, which is kept in the file, allows reading during writes
	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return fmt.Errorf("failed to read journal mode: %w", err)
	}
	if journalMode != "wal" {
		if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
			return fmt.Errorf("failed to enable WAL mode: %w", err)
		}
	}

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer conn.Close()
	if version, err := readSchemaVersion(ctx, conn); err != nil || version >= schemaVersion {
		return err
	}

	// Take the write lock first, so that only one server makes the changes
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("failed to lock database: %w", err)
	}
	defer conn.ExecContext(ctx, "ROLLBACK") // Does nothing after the commit
	version, err := readSchemaVersion(ctx, conn)
	if err != nil || version >= schemaVersion {
		return err
	}
	if err := setUpSchema(ctx, conn, version); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("failed to save schema: %w", err)
	}
	return nil
}

func readSchemaVersion(ctx context.Context, conn *sql.Conn) (version int, err error) {
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("failed to read schema version: %w", err)
	}
	return version, nil
}

// setUpSchema creates the tables, or upgrades those of an older version.
func setUpSchema(ctx context.Context, conn *sql.Conn, version int) error {
	if _, err := conn.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("failed to initialize schema: %w", err)
	}
	for _, column := range [][2]string{
		{"content_truncated", "INTEGER NOT NULL DEFAULT 0"},
		{"content_full", "INTEGER NOT NULL DEFAULT 0"},
		{"read_mark", "BLOB"},
	} {
		if err := addSessionsColumn(ctx, conn, column[0], column[1]); err != nil {
			return fmt.Errorf("failed to update schema: %w", err)
		}
	}
	if version < 1 {
		if err := expireSplitCodexSessions(ctx, conn); err != nil {
			return fmt.Errorf("failed to update index: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("failed to store schema version: %w", err)
	}
	return nil
}

// addSessionsColumn upgrades a database created before a column was added.
// Older servers can still use it: they replace whole rows, which resets the
// columns they do not know, so that the session is then read from the start.
func addSessionsColumn(ctx context.Context, conn *sql.Conn, name, definition string) error {
	var count int
	err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = ?", name).Scan(&count)
	if err != nil || count > 0 {
		return err
	}
	_, err = conn.ExecContext(ctx, "ALTER TABLE sessions ADD COLUMN "+name+" "+definition)
	return err
}

// expireSplitCodexSessions marks for reindexing the Codex sessions that
// continue in a second file (rollout-<time>-<session>_<rollout>.jsonl). Before
// version 1 of the index, only the text of one of the files was indexed.
func expireSplitCodexSessions(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `UPDATE sessions SET file_mtime = 0
		WHERE source = 'codex' AND file_path LIKE '%rollout-%\_%' ESCAPE '\'`)
	return err
}

// Close closes the database connection
func (c *Cache) Close() error {
	return c.db.Close()
}

// IndexedText is what the index holds of a session.
type IndexedText struct {
	Content string
	Partial bool // some of the session was left out; search results say so
	Full    bool // the size limit was reached, so nothing more can be added
	// Mark says where to continue reading. Empty if that is not possible.
	Mark adapters.ReadMark
}

// IndexSession indexes a session for searching
func (c *Cache) IndexSession(session adapters.Session, content string) error {
	return c.IndexText(session, IndexedText{Content: content})
}

// IndexText indexes a session, replacing what the index had of it.
func (c *Cache) IndexText(session adapters.Session, text IndexedText) error {
	tx, err := c.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Tokenize content
	termFreqs, docLength := countTerms(text.Content)

	// Get file modification time
	fileInfo, err := os.Stat(session.FilePath)
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}

	// Insert or update session metadata with content
	_, err = tx.Exec(`
		INSERT OR REPLACE INTO sessions
		(id, source, project_path, file_path, first_message, summary, timestamp, last_indexed, file_mtime, doc_length, content, content_truncated, content_full, read_mark)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, session.ID, session.Source, session.ProjectPath, session.FilePath,
		session.FirstMessage, session.Summary, session.Timestamp.Unix(),
		time.Now().Unix(), fileInfo.ModTime().Unix(), docLength, text.Content, text.Partial, text.Full, markValue(text.Mark))

	if err != nil {
		return fmt.Errorf("failed to insert session: %w", err)
	}

	// Delete old term index entries for this session
	if _, err = tx.Exec("DELETE FROM term_index WHERE session_id = ?", session.ID); err != nil {
		return fmt.Errorf("failed to delete old term index: %w", err)
	}
	if err := addTerms(tx, session.ID, termFreqs); err != nil {
		return err
	}

	// Update global stats
	if err := c.updateStats(tx); err != nil {
		return fmt.Errorf("failed to update stats: %w", err)
	}

	return tx.Commit()
}

// markValue returns a mark as it is stored, NULL when it is empty.
func markValue(mark adapters.ReadMark) any {
	if len(mark) == 0 {
		return nil
	}
	return []byte(mark)
}

// addTerms adds to the frequencies of a session's terms.
func addTerms(tx *sql.Tx, sessionID string, termFreqs map[string]int) error {
	stmt, err := tx.Prepare(`INSERT INTO term_index (term, session_id, term_frequency) VALUES (?, ?, ?)
		ON CONFLICT (term, session_id) DO UPDATE SET term_frequency = term_frequency + excluded.term_frequency`)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}
	defer stmt.Close()

	for term, freq := range termFreqs {
		if _, err = stmt.Exec(term, sessionID, freq); err != nil {
			return fmt.Errorf("failed to insert term: %w", err)
		}
	}
	return nil
}

// Indexed returns what the index holds of a session, if more can be added to
// it. It reports false if the session has to be indexed from the start.
func (c *Cache) Indexed(session adapters.Session) (IndexedText, bool, error) {
	var text IndexedText
	var firstMessage, summary string
	var mark []byte
	err := c.db.QueryRow(`SELECT content, content_truncated, content_full, read_mark, first_message, summary
		FROM sessions WHERE id = ? AND source = ? AND read_mark IS NOT NULL`, session.ID, session.Source).
		Scan(&text.Content, &text.Partial, &text.Full, &mark, &firstMessage, &summary)
	if err == sql.ErrNoRows {
		return IndexedText{}, false, nil
	}
	if err != nil {
		return IndexedText{}, false, fmt.Errorf("failed to read indexed session: %w", err)
	}
	// The indexed text starts with these
	if firstMessage != session.FirstMessage || summary != session.Summary {
		return IndexedText{}, false, nil
	}
	text.Mark = mark
	return text, true, nil
}

// ExtendText replaces previous, as returned by Indexed, by a longer text of the
// same session. The added part must not continue the last word of the previous
// one. If another process changed the session since, its version is kept.
func (c *Cache) ExtendText(session adapters.Session, previous, text IndexedText) error {
	added, ok := strings.CutPrefix(text.Content, previous.Content)
	if !ok {
		return fmt.Errorf("the new text of session %s does not extend the indexed one", session.ID)
	}
	fileInfo, err := os.Stat(session.FilePath)
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}

	tx, err := c.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Comparing the mark keeps two processes from adding the same text twice.
	result, err := tx.Exec(`UPDATE sessions SET project_path = ?, file_path = ?, timestamp = ?, last_indexed = ?,
		file_mtime = ?, content_truncated = ?, content_full = ?, read_mark = ? WHERE id = ? AND read_mark = ?`,
		session.ProjectPath, session.FilePath, session.Timestamp.Unix(), time.Now().Unix(),
		fileInfo.ModTime().Unix(), text.Partial, text.Full, markValue(text.Mark), session.ID, []byte(previous.Mark))
	if err != nil {
		return fmt.Errorf("failed to update session: %w", err)
	}
	if updated, err := result.RowsAffected(); err != nil || updated == 0 {
		return err
	}

	if added != "" {
		termFreqs, length := countTerms(added)
		if _, err := tx.Exec("UPDATE sessions SET content = ?, doc_length = doc_length + ? WHERE id = ?", text.Content, length, session.ID); err != nil {
			return fmt.Errorf("failed to update session text: %w", err)
		}
		if err := addTerms(tx, session.ID, termFreqs); err != nil {
			return err
		}
		if err := c.updateStats(tx); err != nil {
			return fmt.Errorf("failed to update stats: %w", err)
		}
	}
	return tx.Commit()
}

// NeedsReindex checks if a session needs to be reindexed based on file
// modification time. If the file was only moved, for example by being archived
// or compressed, the new location is recorded instead.
func (c *Cache) NeedsReindex(sessionID string, filePath string) (bool, error) {
	var cachedMtime int64
	var cachedPath string
	err := c.db.QueryRow("SELECT file_mtime, file_path FROM sessions WHERE id = ?", sessionID).Scan(&cachedMtime, &cachedPath)

	if err == sql.ErrNoRows {
		return true, nil // Not indexed yet
	}
	if err != nil {
		return false, fmt.Errorf("failed to check cache: %w", err)
	}

	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return false, fmt.Errorf("failed to stat file: %w", err)
	}

	if fileInfo.ModTime().Unix() > cachedMtime {
		return true, nil
	}
	if cachedPath != filePath {
		if _, err := os.Stat(cachedPath); os.IsNotExist(err) {
			if _, err := c.db.Exec("UPDATE sessions SET file_path = ? WHERE id = ?", filePath, sessionID); err != nil {
				return false, fmt.Errorf("failed to update file path: %w", err)
			}
		}
	}
	return false, nil
}

// ProjectPaths returns the names under which a project's sessions may be
// recorded: the path as given, its absolute and symlink-resolved forms, and any
// indexed path that leads to the same directory. Some sources record the
// resolved path and others the path the user typed.
func (c *Cache) ProjectPaths(projectPath string) ([]string, error) {
	resolved := adapters.ResolveProjectPath(projectPath)
	paths := []string{projectPath}
	add := func(path string) {
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	if absolute, err := filepath.Abs(projectPath); err == nil {
		add(absolute)
	}
	add(resolved)

	rows, err := c.db.Query("SELECT DISTINCT project_path FROM sessions")
	if err != nil {
		return nil, fmt.Errorf("failed to list indexed projects: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var indexed string
		if err := rows.Scan(&indexed); err != nil {
			return nil, fmt.Errorf("failed to read indexed project: %w", err)
		}
		// Some sessions have no usable path; those must not resolve to the
		// directory this server happens to run in.
		if filepath.IsAbs(indexed) && adapters.ResolveProjectPath(indexed) == resolved {
			add(indexed)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list indexed projects: %w", err)
	}
	return paths, nil
}

// SearchResult represents a search result with score and matching snippet
type SearchResult struct {
	Session adapters.Session
	Score   float64
	Snippet string // Contextual snippet showing where the match occurred
	Partial bool   // Only part of the session was indexed
}

// Search performs BM25-ranked search across indexed sessions
func (c *Cache) Search(query string, source string, projectPath string, limit int) ([]SearchResult, error) {
	queryTerms := Tokenize(query)
	if len(queryTerms) == 0 {
		return nil, fmt.Errorf("no valid search terms")
	}

	// Get global stats for BM25
	stats, err := c.getStats()
	if err != nil {
		return nil, err
	}

	scorer := NewBM25Scorer(stats.avgDocLength, stats.totalDocs)

	// Get document frequencies for query terms
	docFreqs, err := c.getDocumentFrequencies(queryTerms)
	if err != nil {
		return nil, err
	}

	// Build SQL query with filters - include content for snippet extraction
	sqlQuery := `
		SELECT DISTINCT s.id, s.source, s.project_path, s.file_path,
		       s.first_message, s.summary, s.timestamp, s.doc_length, s.content, s.content_truncated
		FROM sessions s
		JOIN term_index ti ON s.id = ti.session_id
		WHERE ti.term IN (`

	args := make([]interface{}, 0)
	for i, term := range queryTerms {
		if i > 0 {
			sqlQuery += ", "
		}
		sqlQuery += "?"
		args = append(args, term)
	}
	sqlQuery += ")"

	// Add filters
	if source != "" {
		sqlQuery += " AND s.source = ?"
		args = append(args, source)
	}
	if projectPath != "" {
		paths, err := c.ProjectPaths(projectPath)
		if err != nil {
			return nil, err
		}
		sqlQuery += " AND s.project_path IN (?" + strings.Repeat(", ?", len(paths)-1) + ")"
		for _, path := range paths {
			args = append(args, path)
		}
	}

	rows, err := c.db.Query(sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to search: %w", err)
	}
	defer rows.Close()

	var results []SearchResult

	for rows.Next() {
		var session adapters.Session
		var timestampUnix int64
		var docLength int
		var content string
		var partial bool

		err := rows.Scan(&session.ID, &session.Source, &session.ProjectPath,
			&session.FilePath, &session.FirstMessage, &session.Summary,
			&timestampUnix, &docLength, &content, &partial)
		if err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		session.Timestamp = time.Unix(timestampUnix, 0)

		// Get term frequencies for this document
		termFreqs, err := c.getTermFrequencies(session.ID, queryTerms)
		if err != nil {
			return nil, err
		}

		// Calculate BM25 score
		score := scorer.Score(queryTerms, termFreqs, docLength, docFreqs)

		// Extract snippet from cached content
		snippet := GetSnippet(content, queryTerms, 300)

		results = append(results, SearchResult{
			Session: session,
			Score:   score,
			Snippet: snippet,
			Partial: partial,
		})
	}

	// Sort by score (descending)
	sort.Slice(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})

	// Apply limit
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}

	return results, nil
}

// GetSnippet extracts a contextual snippet from content around the first occurrence of query terms
func GetSnippet(content string, queryTerms []string, maxLength int) string {
	if maxLength == 0 {
		maxLength = 300
	}

	contentLower := strings.ToLower(content)

	// Find the earliest position of any query term
	firstPos := len(content)
	matchedTerm := ""

	for _, term := range queryTerms {
		pos := strings.Index(contentLower, term)
		if pos != -1 && pos < firstPos {
			firstPos = pos
			matchedTerm = term
		}
	}

	// If no match found (shouldn't happen), return start of content
	if firstPos == len(content) {
		if len(content) <= maxLength {
			return content
		}
		return content[:maxLength] + "..."
	}

	// Calculate snippet boundaries
	halfLength := maxLength / 2
	start := firstPos - halfLength
	end := firstPos + len(matchedTerm) + halfLength

	// Adjust boundaries
	if start < 0 {
		start = 0
	}
	if end > len(content) {
		end = len(content)
	}

	// Try to start/end at word boundaries
	if start > 0 {
		// Look for space or newline before start
		for i := start; i > 0 && i > start-50; i-- {
			if content[i] == ' ' || content[i] == '\n' {
				start = i + 1
				break
			}
		}
	}

	if end < len(content) {
		// Look for space or newline after end
		for i := end; i < len(content) && i < end+50; i++ {
			if content[i] == ' ' || content[i] == '\n' {
				end = i
				break
			}
		}
	}

	snippet := content[start:end]

	// Add ellipsis if truncated
	if start > 0 {
		snippet = "..." + snippet
	}
	if end < len(content) {
		snippet = snippet + "..."
	}

	return snippet
}

// getStats retrieves global search statistics
type searchStats struct {
	totalDocs    int
	avgDocLength float64
}

func (c *Cache) getStats() (*searchStats, error) {
	var totalDocs int
	var avgDocLength float64

	err := c.db.QueryRow("SELECT value FROM search_stats WHERE key = 'total_docs'").Scan(&totalDocs)
	if err != nil {
		return nil, fmt.Errorf("failed to get total_docs: %w", err)
	}

	err = c.db.QueryRow("SELECT value FROM search_stats WHERE key = 'avg_doc_length'").Scan(&avgDocLength)
	if err != nil {
		return nil, fmt.Errorf("failed to get avg_doc_length: %w", err)
	}

	return &searchStats{
		totalDocs:    totalDocs,
		avgDocLength: avgDocLength,
	}, nil
}

// updateStats recalculates and updates global statistics
func (c *Cache) updateStats(tx *sql.Tx) error {
	var totalDocs int
	var totalLength int64

	err := tx.QueryRow("SELECT COUNT(*), COALESCE(SUM(doc_length), 0) FROM sessions").Scan(&totalDocs, &totalLength)
	if err != nil {
		return fmt.Errorf("failed to calculate stats: %w", err)
	}

	avgDocLength := 0.0
	if totalDocs > 0 {
		avgDocLength = float64(totalLength) / float64(totalDocs)
	}

	if _, err = tx.Exec("UPDATE search_stats SET value = ? WHERE key = 'total_docs'", totalDocs); err != nil {
		return err
	}

	if _, err = tx.Exec("UPDATE search_stats SET value = ? WHERE key = 'avg_doc_length'", avgDocLength); err != nil {
		return err
	}

	return nil
}

// getDocumentFrequencies returns the number of documents containing each term
func (c *Cache) getDocumentFrequencies(terms []string) (map[string]int, error) {
	freqs := make(map[string]int)

	query := "SELECT term, COUNT(DISTINCT session_id) FROM term_index WHERE term IN ("
	args := make([]interface{}, len(terms))
	for i, term := range terms {
		if i > 0 {
			query += ", "
		}
		query += "?"
		args[i] = term
	}
	query += ") GROUP BY term"

	rows, err := c.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get document frequencies: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var term string
		var count int
		if err := rows.Scan(&term, &count); err != nil {
			return nil, err
		}
		freqs[term] = count
	}

	return freqs, nil
}

// getTermFrequencies returns term frequencies for a specific document
func (c *Cache) getTermFrequencies(sessionID string, terms []string) (map[string]int, error) {
	freqs := make(map[string]int)

	query := "SELECT term, term_frequency FROM term_index WHERE session_id = ? AND term IN ("
	args := []interface{}{sessionID}
	for i, term := range terms {
		if i > 0 {
			query += ", "
		}
		query += "?"
		args = append(args, term)
	}
	query += ")"

	rows, err := c.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get term frequencies: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var term string
		var freq int
		if err := rows.Scan(&term, &freq); err != nil {
			return nil, err
		}
		freqs[term] = freq
	}

	return freqs, nil
}
