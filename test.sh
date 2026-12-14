#!/bin/bash
# Smoke test: ./test.sh http://localhost:8080   (or http://<EC2_IP>)
# Needs any small image named test.jpg in this folder.
B=${1:-http://localhost:8080}
A=$(uuidgen 2>/dev/null || cat /proc/sys/kernel/random/uuid)

echo "== health";        curl -s --max-time 10 $B/health; echo
echo "== put album";     curl -s --max-time 10 -X PUT $B/albums/$A -H 'Content-Type: application/json' \
  -d "{\"album_id\":\"$A\",\"title\":\"Trip\",\"description\":\"Cancun\",\"owner\":\"me@neu.edu\"}"; echo
echo "== put again (idempotent)"; curl -s --max-time 10 -o /dev/null -w "%{http_code}\n" -X PUT $B/albums/$A \
  -H 'Content-Type: application/json' -d "{\"album_id\":\"$A\",\"title\":\"Trip\",\"description\":\"Cancun\",\"owner\":\"me@neu.edu\"}"
echo "== get album";     curl -s --max-time 10 $B/albums/$A; echo
echo "== missing album"; curl -s --max-time 10 -w " %{http_code}\n" $B/albums/does-not-exist
echo "== list count";    curl -s --max-time 10 $B/albums | grep -o '"album_id"' | wc -l

echo "== upload"
R=$(curl -s --max-time 10 -w " %{http_code}" -F "photo=@test.jpg" $B/albums/$A/photos); echo "$R"
P=$(echo "$R" | grep -o '"photo_id":"[^"]*"' | cut -d'"' -f4)
sleep 1
S=$(curl -s --max-time 10 $B/albums/$A/photos/$P); echo "$S"
U=$(echo "$S" | sed -n 's/.*"url":"\([^"]*\)".*/\1/p')
echo "== fetch url -> expect 200"; curl -s --max-time 10 -o /dev/null -w "%{http_code}\n" "$U"
echo "== delete";        curl -s --max-time 10 -w " %{http_code}\n" -X DELETE $B/albums/$A/photos/$P
echo "== get after delete -> 404"; curl -s --max-time 10 -o /dev/null -w "%{http_code}\n" $B/albums/$A/photos/$P
echo "== url after delete -> 404"; curl -s --max-time 10 -o /dev/null -w "%{http_code}\n" "$U"

echo "== 50 concurrent uploads to same album: duplicate seqs listed below (should be none)"
seq 1 50 | xargs -P 50 -I{} curl -s --max-time 10 -F "photo=@test.jpg" $B/albums/$A/photos > /tmp/seq.txt
grep -o '"seq":[0-9]*' /tmp/seq.txt | sort | uniq -d
echo "seq range: $(grep -o '"seq":[0-9]*' /tmp/seq.txt | cut -d: -f2 | sort -n | head -1) .. $(grep -o '"seq":[0-9]*' /tmp/seq.txt | cut -d: -f2 | sort -n | tail -1)  (expect 2 .. 51)"
