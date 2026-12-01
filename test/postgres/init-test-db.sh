#!/bin/bash
set -e

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<-EOSQL
	-- This database is disposable. The fixtures create operator roles and
	-- temporarily disable FK checks to represent lost attempt metadata.
	CREATE USER test_user WITH SUPERUSER PASSWORD 'password';
	CREATE DATABASE test_rollupsdb OWNER test_user;
	GRANT CONNECT ON DATABASE test_rollupsdb TO test_user;
	GRANT CREATE ON DATABASE test_rollupsdb TO test_user;
	GRANT TEMP ON DATABASE test_rollupsdb TO test_user;
EOSQL

