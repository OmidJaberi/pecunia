# pecunia
Personal Finance Manager

## Run
    go run ./cmd/pecunia-api

Run it from the project root, then open http://127.0.0.1:8080.
Use **Import JSON** to load `vault.json` and `exchange_rates.json`.

There is no login, so the server listens on this computer only.
`PECUNIA_ADDR` changes the address. Data is stored in `pecunia.db`.
