package main

import (
	"database/sql"
	"net/http"
	"strings"
)

// Sorting for folder listings and search results, and file search.

// fileOrder turns ?sort=name|size|added&order=asc|desc into an ORDER BY
// clause for files (alias f). Only whitelisted columns ever reach SQL.
func fileOrder(sort, order string) string {
	dir := " ASC"
	if order == "desc" {
		dir = " DESC"
	}
	switch sort {
	case "size":
		return "f.size" + dir + ", f.name COLLATE NOCASE"
	case "added":
		return "f.created_at" + dir + ", f.name COLLATE NOCASE"
	}
	return "f.name COLLATE NOCASE" + dir
}

// folderOrder is the same for folders (alias d). Folders have no size, so
// a size sort lists them by name.
func folderOrder(sort, order string) string {
	dir := " ASC"
	if order == "desc" {
		dir = " DESC"
	}
	if sort == "added" {
		return "d.created_at" + dir + ", d.name COLLATE NOCASE"
	}
	if sort == "size" {
		dir = " ASC"
	}
	return "d.name COLLATE NOCASE" + dir
}

// attachShares fills in the share links of the given files and folders.
func (s *Store) attachShares(files []*File, folders []*Folder) error {
	if len(files)+len(folders) == 0 {
		return nil
	}
	byFile, byFolder := map[string]*File{}, map[string]*Folder{}
	var args []any
	for _, f := range files {
		byFile[f.ID] = f
		args = append(args, f.ID)
	}
	for _, d := range folders {
		byFolder[d.ID] = d
		args = append(args, d.ID)
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	shares, err := s.queryShares(`SELECT `+shareCols+` FROM shares sh
		WHERE sh.file_id IN (`+marks+`) OR sh.folder_id IN (`+marks+`) ORDER BY sh.created_at`, append(args, args...)...)
	if err != nil {
		return err
	}
	if err := s.attachPeople(byFile, byFolder, marks, args); err != nil {
		return err
	}
	for _, sh := range shares {
		if sh.FileID != nil && byFile[*sh.FileID] != nil {
			f := byFile[*sh.FileID]
			f.Shares = append(f.Shares, sh)
		} else if sh.FolderID != nil && byFolder[*sh.FolderID] != nil {
			d := byFolder[*sh.FolderID]
			d.Shares = append(d.Shares, sh)
		}
	}
	return nil
}

const searchLimit = 200

// liveTree is a CTE of every live folder of a user with its full path.
const liveTree = `WITH RECURSIVE tree(id, path) AS (
		SELECT id, name FROM folders WHERE owner_id=? AND parent_id IS NULL AND deleted_at IS NULL
		UNION ALL SELECT d.id, tree.path || '/' || d.name FROM folders d JOIN tree ON d.parent_id=tree.id WHERE d.deleted_at IS NULL
	) `

// searchTerms splits a query into words; every word must match the name.
func searchTerms(q string) []string {
	var out []string
	for _, w := range strings.Fields(q) {
		if len(out) == 8 {
			break
		}
		out = append(out, likePattern(w))
	}
	return out
}

// search finds a user's live files and folders whose names contain every
// word of q. Path is the containing folder ("" = top level).
func (s *Store) search(ownerID int64, q, sort, order string) ([]*Folder, []*File, bool, error) {
	terms := searchTerms(q)
	if len(terms) == 0 {
		return []*Folder{}, []*File{}, false, nil
	}
	fileWhere, folderWhere := "", ""
	var termArgs []any
	for _, t := range terms {
		fileWhere += ` AND f.name LIKE ? ESCAPE '\'`
		folderWhere += ` AND d.name LIKE ? ESCAPE '\'`
		termArgs = append(termArgs, t)
	}

	rows, err := s.db.Query(liveTree+`SELECT COALESCE(tree.path, ''), `+fileCols+` FROM files f
		LEFT JOIN tree ON f.folder_id=tree.id
		WHERE f.owner_id=? AND f.deleted_at IS NULL AND (f.folder_id IS NULL OR tree.id IS NOT NULL)
		AND (f.expires_at IS NULL OR f.expires_at>?)`+fileWhere+`
		ORDER BY `+fileOrder(sort, order)+` LIMIT ?`,
		append(append([]any{ownerID, ownerID, now()}, termArgs...), searchLimit+1)...)
	if err != nil {
		return nil, nil, false, err
	}
	files := []*File{}
	for rows.Next() {
		var path string
		f, err := scanFile(prefixScanner{rows, &path})
		if err != nil {
			rows.Close()
			return nil, nil, false, err
		}
		f.Path = path
		files = append(files, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}

	rows, err = s.db.Query(liveTree+`SELECT tree.path, `+folderCols+` FROM folders d
		JOIN tree ON tree.id=d.id WHERE 1=1`+folderWhere+`
		ORDER BY `+folderOrder(sort, order)+` LIMIT ?`,
		append(append([]any{ownerID}, termArgs...), searchLimit+1)...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()
	folders := []*Folder{}
	for rows.Next() {
		var path string
		d, err := scanFolder(prefixScanner{rows, &path})
		if err != nil {
			return nil, nil, false, err
		}
		if i := strings.LastIndex(path, "/"); i >= 0 {
			d.Path = path[:i]
		}
		d.Shares = []*Share{}
		folders = append(folders, d)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}
	more := len(files) > searchLimit || len(folders) > searchLimit
	files, folders = files[:min(len(files), searchLimit)], folders[:min(len(folders), searchLimit)]
	return folders, files, more, s.attachShares(files, folders)
}

func (a *App) handleSearch(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	text := strings.TrimSpace(q.Get("q"))
	if len(text) > 200 {
		httpError(w, http.StatusBadRequest, "search text is too long")
		return
	}
	folders, files, more, err := a.store.search(u.ID, text, q.Get("sort"), q.Get("order"))
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": text, "folders": folders, "files": files, "truncated": more})
}

// attachPeople fills in who each item is shared with.
func (s *Store) attachPeople(byFile map[string]*File, byFolder map[string]*Folder, marks string, args []any) error {
	rows, err := s.db.Query(`SELECT p.file_id, p.folder_id, u.username FROM user_shares p JOIN users u ON u.id=p.recipient_id
		WHERE p.file_id IN (`+marks+`) OR p.folder_id IN (`+marks+`) ORDER BY u.username`, append(args, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var file, folder sql.NullString
		var name string
		if err := rows.Scan(&file, &folder, &name); err != nil {
			return err
		}
		if f := byFile[file.String]; file.Valid && f != nil {
			f.People = append(f.People, name)
		} else if d := byFolder[folder.String]; folder.Valid && d != nil {
			d.People = append(d.People, name)
		}
	}
	return rows.Err()
}

func (s *Store) attachPeopleTo(files []*File, folders []*Folder) error {
	if len(files)+len(folders) == 0 {
		return nil
	}
	byFile, byFolder := map[string]*File{}, map[string]*Folder{}
	var args []any
	for _, f := range files {
		byFile[f.ID] = f
		args = append(args, f.ID)
	}
	for _, d := range folders {
		byFolder[d.ID] = d
		args = append(args, d.ID)
	}
	return s.attachPeople(byFile, byFolder, strings.TrimSuffix(strings.Repeat("?,", len(args)), ","), args)
}
