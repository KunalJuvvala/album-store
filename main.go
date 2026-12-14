package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

var (
	db          *sql.DB
	jobs        = make(chan string, 20000)
	incomingDir = envOr("INCOMING_DIR", "/data/incoming") // raw uploads (not served)
	photoDir    = envOr("PHOTO_DIR", "/data/photos")      // processed files (served at /files/)
	baseURL     = os.Getenv("BASE_URL")                   // e.g. http://1.2.3.4
)

const schema = `
CREATE TABLE IF NOT EXISTS albums (
  album_id    TEXT PRIMARY KEY,
  title       TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  owner       TEXT NOT NULL DEFAULT '',
  next_seq    INT  NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS photos (
  photo_id   TEXT PRIMARY KEY,
  album_id   TEXT NOT NULL REFERENCES albums(album_id),
  seq        INT  NOT NULL,
  status     TEXT NOT NULL DEFAULT 'processing',
  url        TEXT,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (album_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_photos_pending ON photos(updated_at) WHERE status = 'processing';`

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	var err error
	db, err = sql.Open("postgres", os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	for i := 0; i < 30; i++ { // wait for Postgres to start
		if err = db.Ping(); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		log.Fatal("db not reachable: ", err)
	}
	db.SetMaxOpenConns(80)
	db.SetMaxIdleConns(80)
	if _, err := db.Exec(schema); err != nil {
		log.Fatal(err)
	}
	os.MkdirAll(incomingDir, 0755)
	os.MkdirAll(photoDir, 0755)

	for i := 0; i < 16; i++ {
		go worker()
	}
	go sweeper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok"}) // no DB call: always fast
	})
	mux.HandleFunc("PUT /albums/{album_id}", putAlbum)
	mux.HandleFunc("GET /albums/{album_id}", getAlbum)
	mux.HandleFunc("GET /albums", listAlbums)
	mux.HandleFunc("POST /albums/{album_id}/photos", uploadPhoto)
	mux.HandleFunc("GET /albums/{album_id}/photos/{photo_id}", getPhoto)
	mux.HandleFunc("DELETE /albums/{album_id}/photos/{photo_id}", deletePhoto)
	mux.Handle("GET /files/", http.StripPrefix("/files/", http.FileServer(http.Dir(photoDir))))

	log.Println("listening on :8080")
	log.Fatal(http.ListenAndServe(":8080", mux))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) { writeJSON(w, 404, map[string]string{"error": "not found"}) }
func serverErr(w http.ResponseWriter, e error) {
	log.Println("ERROR:", e)
	writeJSON(w, 500, map[string]string{"error": "internal"})
}

type Album struct {
	AlbumID     string `json:"album_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Owner       string `json:"owner"`
}

// PUT /albums/{album_id} — idempotent upsert (same id never creates two rows).
func putAlbum(w http.ResponseWriter, r *http.Request) {
	var a Album
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid json"})
		return
	}
	a.AlbumID = r.PathValue("album_id") // path id is the source of truth
	_, err := db.Exec(`
		INSERT INTO albums (album_id, title, description, owner) VALUES ($1,$2,$3,$4)
		ON CONFLICT (album_id) DO UPDATE
		SET title = EXCLUDED.title, description = EXCLUDED.description, owner = EXCLUDED.owner`,
		a.AlbumID, a.Title, a.Description, a.Owner)
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, 200, a)
}

func getAlbum(w http.ResponseWriter, r *http.Request) {
	var a Album
	err := db.QueryRow(`SELECT album_id, title, description, owner FROM albums WHERE album_id=$1`,
		r.PathValue("album_id")).Scan(&a.AlbumID, &a.Title, &a.Description, &a.Owner)
	if errors.Is(err, sql.ErrNoRows) {
		notFound(w)
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, 200, a)
}

func listAlbums(w http.ResponseWriter, r *http.Request) {
	rows, err := db.Query(`SELECT album_id, title, description, owner FROM albums`)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	out := make([]Album, 0, 1024) // [] not null when empty
	for rows.Next() {
		var a Album
		if err := rows.Scan(&a.AlbumID, &a.Title, &a.Description, &a.Owner); err != nil {
			serverErr(w, err)
			return
		}
		out = append(out, a)
	}
	writeJSON(w, 200, out)
}

// POST /albums/{album_id}/photos — stream file to disk, assign seq, enqueue, return 202.
func uploadPhoto(w http.ResponseWriter, r *http.Request) {
	albumID := r.PathValue("album_id")
	mr, err := r.MultipartReader() // streams; no buffering of large files in memory
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "expected multipart/form-data"})
		return
	}
	photoID := uuid.NewString()
	tmp := filepath.Join(incomingDir, photoID)
	got := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad multipart"})
			return
		}
		if part.FormName() != "photo" {
			part.Close()
			continue
		}
		f, err := os.Create(tmp)
		if err != nil {
			serverErr(w, err)
			return
		}
		_, err = io.Copy(f, part)
		f.Close()
		if err != nil {
			os.Remove(tmp)
			writeJSON(w, 400, map[string]string{"error": "upload interrupted"})
			return
		}
		got = true
		break
	}
	if !got {
		writeJSON(w, 400, map[string]string{"error": "missing 'photo' field"})
		return
	}

	// seq assigned synchronously, atomically: the UPDATE row-locks this album,
	// so concurrent uploads to the same album get 1,2,3... with no gaps/dupes.
	var seq int
	err = db.QueryRow(`
		WITH s AS (
		  UPDATE albums SET next_seq = next_seq + 1 WHERE album_id = $1 RETURNING next_seq
		)
		INSERT INTO photos (photo_id, album_id, seq) SELECT $2, $1, next_seq FROM s
		RETURNING seq`, albumID, photoID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) { // album does not exist
		os.Remove(tmp)
		notFound(w)
		return
	}
	if err != nil {
		os.Remove(tmp)
		serverErr(w, err)
		return
	}

	select {
	case jobs <- photoID:
	default: // queue full: sweeper will pick it up
	}
	writeJSON(w, 202, map[string]any{"photo_id": photoID, "seq": seq, "status": "processing"})
}

func getPhoto(w http.ResponseWriter, r *http.Request) {
	var id, album, status string
	var seq int
	var url sql.NullString
	err := db.QueryRow(`SELECT photo_id, album_id, seq, status, url FROM photos WHERE photo_id=$1 AND album_id=$2`,
		r.PathValue("photo_id"), r.PathValue("album_id")).Scan(&id, &album, &seq, &status, &url)
	if errors.Is(err, sql.ErrNoRows) {
		notFound(w)
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	resp := map[string]any{"photo_id": id, "album_id": album, "seq": seq, "status": status}
	if status == "completed" {
		resp["url"] = url.String
	}
	writeJSON(w, 200, resp)
}

// DELETE — remove the row first (GET then 404s), then both possible files (URL then 404s).
func deletePhoto(w http.ResponseWriter, r *http.Request) {
	var id string
	err := db.QueryRow(`DELETE FROM photos WHERE photo_id=$1 AND album_id=$2 RETURNING photo_id`,
		r.PathValue("photo_id"), r.PathValue("album_id")).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		notFound(w)
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	os.Remove(filepath.Join(photoDir, id))
	os.Remove(filepath.Join(incomingDir, id))
	writeJSON(w, 200, map[string]string{"photo_id": id, "status": "deleted"})
}

func worker() {
	for id := range jobs {
		if err := process(id); err != nil {
			log.Println("process failed (sweeper will retry):", id, err)
		}
	}
}

// process "publishes" the upload: move it to the served folder and mark completed.
// Idempotent: safe if run twice (sweeper retry) or if the photo was deleted meanwhile.
func process(id string) error {
	src := filepath.Join(incomingDir, id)
	dst := filepath.Join(photoDir, id)
	if err := os.Rename(src, dst); err != nil {
		if _, statErr := os.Stat(dst); statErr != nil {
			// neither file exists: photo was deleted, nothing to do
			db.Exec(`UPDATE photos SET status='failed' WHERE photo_id=$1 AND status='processing'`, id)
			return nil
		}
	}
	res, err := db.Exec(`UPDATE photos SET status='completed', url=$2, updated_at=now()
	                     WHERE photo_id=$1 AND status='processing'`, id, baseURL+"/files/"+id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var x int
		if db.QueryRow(`SELECT 1 FROM photos WHERE photo_id=$1`, id).Scan(&x) == sql.ErrNoRows {
			os.Remove(dst) // deleted while we were processing: don't leave the file served
		}
	}
	return nil
}

// sweeper re-queues photos stuck in 'processing' (worker crash, full queue, app restart).
func sweeper() {
	for range time.Tick(5 * time.Second) {
		rows, err := db.Query(`
			UPDATE photos SET updated_at = now()
			WHERE photo_id IN (SELECT photo_id FROM photos WHERE status='processing'
			                   AND updated_at < now() - interval '10 seconds' LIMIT 500)
			RETURNING photo_id`)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id string
			rows.Scan(&id)
			select {
			case jobs <- id:
			default:
			}
		}
		rows.Close()
	}
}
