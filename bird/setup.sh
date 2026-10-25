#!/bin/sh
# BIRD mini-dev (PostgreSQL) as an eval set: https://huggingface.co/datasets/birdsql/bird_mini_dev
#   bird/setup.sh questions          # HF questions → bird/bird.jsonl (no hint) + bird/bird-evidence.jsonl (hint appended)
#   bird/setup.sh restore <dump.sql> # BIRD_dev.sql → DB `bird` + vector DB `vectors_bird` in the pgvector container
set -eu
cd "$(dirname "$0")"
case "${1:-}" in
questions)
	curl -fsSL -o mini_dev_pg.json https://huggingface.co/datasets/birdsql/bird_mini_dev/resolve/main/data/mini_dev_pg-00000-of-00001.json
	jq -c '.[] | {id: "bird-\(.question_id)", question, expected_sql: .SQL, tags: [.difficulty, .db_id]}' mini_dev_pg.json > bird.jsonl
	jq -c '.[] | {id: "bird-\(.question_id)", question: "\(.question)\nHint: \(.evidence)", expected_sql: .SQL, tags: [.difficulty, .db_id]}' mini_dev_pg.json > bird-evidence.jsonl
	rm mini_dev_pg.json
	wc -l bird.jsonl bird-evidence.jsonl
	;;
restore)
	dump=${2:?usage: setup.sh restore <BIRD_dev.sql>}
	psql="docker compose exec -T pgvector psql -v ON_ERROR_STOP=1 -U postgres"
	$psql -d postgres -c "CREATE DATABASE bird" -c "CREATE DATABASE vectors_bird"
	# dump objects are owned by the BIRD authors' role; drop the OWNER TO lines so everything belongs to postgres
	grep -v '^ALTER .* OWNER TO ' "$dump" | $psql -q -d bird
	$psql -d bird <<'SQL'
GRANT CONNECT ON DATABASE bird TO source_ro;
GRANT USAGE ON SCHEMA public TO source_ro;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO source_ro;
ANALYZE;
SQL
	echo "SOURCE_DATABASE_URL=postgres://source_ro:source_ro@localhost:5432/bird"
	echo "VECTOR_DATABASE_URL=postgres://postgres:postgres@localhost:5432/vectors_bird"
	;;
*)
	sed -n '2,4p' "$0"
	exit 2
	;;
esac
