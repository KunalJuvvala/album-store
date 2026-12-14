#!/bin/bash
# Run on the EC2 instance from inside the repo folder: ./deploy.sh
set -e
git pull || true

# Postgres (created once; kept across redeploys)
sudo docker network create albumnet 2>/dev/null || true
if ! sudo docker ps -a --format '{{.Names}}' | grep -q '^pg$'; then
  sudo docker run -d --name pg --network albumnet --restart always \
    -e POSTGRES_PASSWORD=pass -e POSTGRES_DB=albums \
    -v pgdata:/var/lib/postgresql/data postgres:16 \
    -c max_connections=200 -c synchronous_commit=off -c shared_buffers=512MB
fi

# App
sudo docker build -t album-app .
sudo docker rm -f app 2>/dev/null || true
IP=$(curl -s http://checkip.amazonaws.com)
sudo docker run -d --name app --network albumnet --restart always -p 80:8080 \
  -e DATABASE_URL="postgres://postgres:pass@pg:5432/albums?sslmode=disable" \
  -e BASE_URL="http://$IP" \
  -v photos:/data album-app

sleep 3
curl -s http://localhost/health && echo
echo "Base URL: http://$IP"
