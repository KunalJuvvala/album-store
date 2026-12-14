# Album Store (CS 6650 Final Mastery)

Go service implementing the ChaosArena `v1-album-store` contract.
**Stack:** Go 1.22 (net/http) · PostgreSQL 16 · Docker · one EC2 instance in us-west-2.

## Report

**1. Submissions before passing all critical scenarios / most common failure**
[FILL IN: number of submissions and the most common failure, from the ChaosArena run reports.]

**2. Where are photo files stored, and why?**
On the EC2 instance's disk, in a Docker volume. Uploads land in `/data/incoming` and the worker moves them to `/data/photos`, which the app serves at `/files/<photo_id>`. That gives a stable URL that returns 200 with no S3 credentials, presigned-URL expiry, or public-bucket setup, and serving from local disk is fast. The trade-off is that files live on one machine, so scaling out would mean moving them to S3.

**3. Deployment setup**
One EC2 instance (t3) in us-west-2, the same region as ChaosArena, to keep network latency low. Two Docker containers on a user-defined bridge network: the Go app (host port 80 → container 8080) and Postgres 16 (not exposed publicly; the app reaches it by container name `pg`). `deploy.sh` pulls from Git, rebuilds the image and restarts the app container.

**4. Reverse proxy / load balancer?**
No. With a single instance, Go's `net/http` already serves each request on its own goroutine, so a proxy would only add a hop. The app keeps no state in memory (everything is in Postgres and on disk), so an ALB could go in front later. The catch is that photo files would first have to move to S3.

**5. How does the background worker get notified?**
Through an in-process buffered Go channel (capacity 20,000) acting as a queue. The POST handler pushes the `photo_id` after the database insert commits, and 16 worker goroutines consume it. As a backup, a sweeper goroutine polls every 5 s for photos stuck in `processing` for more than 10 s and re-queues them. That covers a full channel, a crashed worker, or an app restart.

**6. Why assign `seq` in the POST handler, and how is it correct under concurrency?**
The client gets its `seq` back right away in the 202, and the order reflects when uploads *arrived*, not when processing happened to finish. Correctness comes from one atomic statement:
`WITH s AS (UPDATE albums SET next_seq = next_seq + 1 WHERE album_id=$1 RETURNING next_seq) INSERT INTO photos ... SELECT ... FROM s`.
The UPDATE takes a row lock on that album, so concurrent uploads to the same album are serialized and get 1, 2, 3… with no duplicates. Uploads to different albums don't block each other. `UNIQUE(album_id, seq)` is a database-level safety net.

**7. What if the worker crashes halfway?**
The photo row stays `processing` in Postgres and the raw file stays in `/data/incoming`. The sweeper re-queues it after 10 s. Processing is idempotent: the file move tolerates "already moved", and the status update only applies `WHERE status='processing'`, so running it twice is harmless. If the photo was deleted mid-processing, the worker sees the row is gone and removes the file, so the URL never comes back to life.

**8. Database schema**
- `albums(album_id PK, title, description, owner, next_seq)`: album metadata plus the per-album seq counter, so the counter and the album row share one lock.
- `photos(photo_id PK, album_id FK, seq, status, url, updated_at, UNIQUE(album_id, seq))`: one row per upload, tracking its lifecycle (`processing` → `completed`/`failed`).

Two tables because albums to photos is one-to-many, and Postgres gives the transactional guarantees `seq` needs.

**9. Indexes**
- Primary keys on `albums.album_id` and `photos.photo_id`, for O(log n) point lookups on every GET, PUT and DELETE.
- `UNIQUE(album_id, seq)`, which enforces seq uniqueness and also indexes photos by album.
- Partial index `photos(updated_at) WHERE status='processing'`, which keeps the sweeper's query cheap because it only indexes the few in-flight rows.

**10. Hardest load-testing scenario / bottleneck**
[FILL IN from the run report: e.g., S15 Large Payload, and what limited it — upload bandwidth, disk writes, or DB connections.]

**11. Most impactful change for load scores**
[FILL IN with before/after scores. Candidates: deploying in us-west-2 next to ChaosArena, streaming uploads to disk instead of buffering in memory, Postgres `synchronous_commit=off`, connection pool sizing.]

**12. Concurrent writes**
Album creates are an idempotent upsert (`INSERT … ON CONFLICT (album_id) DO UPDATE`), so concurrent or repeated PUTs never create duplicates and different albums never contend. Photo uploads contend only on their own album's row lock (see Q6). The pool is capped at 80 connections, below Postgres's `max_connections=200`. `synchronous_commit=off` cuts commit latency, at the cost of possibly losing the last few milliseconds of commits if Postgres itself crashes.

**13. A bug and how I diagnosed it**
While testing locally, my test script froze right after a successful upload. The server log showed every request answered normally, so the bug was in the client. `curl -w " %{http_code}"` appended the status code on a new line after the JSON, and the `sed` that extracted `photo_id` passed that line through. The URL became `.../photos/<id>` followed by a separate argument `202`, and curl tried to connect to a host named "202" and hung. I fixed it by extracting the id with `grep -o '"photo_id":"[^"]*"' | cut`, and I added `--max-time 10` to every request so a hang can't happen silently again.

**14. Local testing**
Postgres 16 in Docker on port 5433 (5432 was taken by a local install), the app via `go run .`, and `test.sh`. It checks health, PUT idempotency, GET/404, list, upload → poll → completed, fetching the URL (200), DELETE, and 404 on both the record and the file afterwards. It then fires 50 concurrent uploads at the same album and checks for duplicate seqs. Result: seqs 2..51, no duplicates.

**15. With another week**
[FILL IN in your own words. Suggested: move photos to S3 and run 2+ stateless app instances behind an ALB with SQS (or Postgres-backed) job queueing, so the system scales horizontally and survives losing an instance.]

**16. Value added beyond Claude**
[FILL IN honestly in your own words.]

## Run locally
```bash
docker run -d --name pg -p 5433:5432 -e POSTGRES_PASSWORD=pass -e POSTGRES_DB=albums postgres:16
DATABASE_URL="postgres://postgres:pass@localhost:5433/albums?sslmode=disable" \
INCOMING_DIR=/tmp/in PHOTO_DIR=/tmp/ph BASE_URL=http://localhost:8080 go run .
./test.sh http://localhost:8080
```

## Deploy (EC2, Amazon Linux 2023)
```bash
sudo dnf install -y docker git && sudo systemctl enable --now docker
git clone https://github.com/KunalJuvvala/album-store.git && cd album-store && ./deploy.sh
```
