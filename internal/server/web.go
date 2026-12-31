package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/OmidJaberi/pecunia/internal/domain"
	"github.com/OmidJaberi/pecunia/internal/exchangegraph"
)

//go:embed web/index.html
var indexHTML []byte

// The browser view works on a single local user.
var localUser = uuid.MustParse("00000000-0000-0000-0000-000000000001")

var categories = []string{"investment", "income", "loan", "spending"}

type item struct {
	Name   string                     `json:"name"`
	Type   string                     `json:"type"`
	Amount string                     `json:"amount"`
	Unit   string                     `json:"unit"`
	Extra  map[string]json.RawMessage `json:"extra,omitempty"`
}

// rate means: 1 From = Rate To.
type rate struct {
	From string `json:"from"`
	To   string `json:"to"`
	Rate string `json:"rate"`
}

type vault struct {
	Items []item `json:"items"`
	Rates []rate `json:"rates"`
}

func (api *API) EnsureLocalUser() error {
	_, err := api.DB.Exec(`INSERT OR IGNORE INTO users (id, name, created_at) VALUES (?, 'local', ?)`, localUser, time.Now().Unix())
	return err
}

func (api *API) webRoutes(r chi.Router) {
	r.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	r.Get("/api/vault", func(w http.ResponseWriter, _ *http.Request) { api.reply(w) })
	r.Put("/api/vault", api.putVault)
	r.Post("/api/import", api.importJSON)
	r.Get("/api/export/vault.json", api.export)
	r.Get("/api/export/exchange_rates.json", api.export)
}

func (api *API) load() (v vault, err error) {
	v = vault{Items: []item{}, Rates: []rate{}}
	rows, err := api.DB.Query(`SELECT a.name, a.category, a.amount, a.currency_code, COALESCE(x.data, '')
		FROM assets a LEFT JOIN asset_extras x ON x.asset_id = a.id
		WHERE a.user_id = ? ORDER BY a.rowid`, localUser)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var it item
		var extra string
		if err := rows.Scan(&it.Name, &it.Type, &it.Amount, &it.Unit, &extra); err != nil {
			return v, err
		}
		if extra != "" {
			if err := json.Unmarshal([]byte(extra), &it.Extra); err != nil {
				return v, err
			}
		}
		v.Items = append(v.Items, it)
	}
	if err := rows.Close(); err != nil {
		return v, err
	}
	rs, err := api.DB.Query(`SELECT from_currency, to_currency, rate FROM exchange_rates WHERE user_id = ? ORDER BY rowid`, localUser)
	if err != nil {
		return v, err
	}
	defer rs.Close()
	for rs.Next() {
		var r rate
		if err := rs.Scan(&r.From, &r.To, &r.Rate); err != nil {
			return v, err
		}
		v.Rates = append(v.Rates, r)
	}
	return v, rs.Err()
}

func validate(v vault) error {
	names := map[string]bool{}
	for _, it := range v.Items {
		if it.Name == "" || names[it.Name] {
			return fmt.Errorf("every item needs its own name (problem: %q)", it.Name)
		}
		names[it.Name] = true
		if !strings.Contains(" "+strings.Join(categories, " ")+" ", " "+it.Type+" ") {
			return fmt.Errorf("%s: unknown type %q", it.Name, it.Type)
		}
		if !json.Valid([]byte(it.Amount)) || it.Unit == "" || !isNumber(it.Amount) {
			return fmt.Errorf("%s: needs a numeric amount and a unit", it.Name)
		}
	}
	pairs := map[string]bool{}
	for _, r := range v.Rates {
		d, err := decimal.NewFromString(r.Rate)
		if err != nil || !json.Valid([]byte(r.Rate)) || !d.IsPositive() || r.From == "" || r.To == "" || r.From == r.To {
			return errors.New("each rate needs two different units and a number above 0")
		}
		a, b := min(r.From, r.To), max(r.From, r.To)
		if pairs[a+"\x00"+b] {
			return fmt.Errorf("%s and %s have two rates; keep one", a, b)
		}
		pairs[a+"\x00"+b] = true
	}
	return nil
}

func isNumber(s string) bool {
	_, err := decimal.NewFromString(s)
	return err == nil
}

// save replaces the local user's data in one transaction.
func (api *API) save(v vault) error {
	tx, err := api.DB.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		if err == nil {
			_, err = tx.Exec(q, args...)
		}
	}
	currency := func(c string) {
		exec(`INSERT OR IGNORE INTO currencies (code, name, symbol, decimals) VALUES (?, ?, '', 2)`, c, c)
	}
	exec(`DELETE FROM asset_extras WHERE asset_id IN (SELECT id FROM assets WHERE user_id = ?)`, localUser)
	exec(`DELETE FROM assets WHERE user_id = ?`, localUser)
	exec(`DELETE FROM exchange_rates WHERE user_id = ?`, localUser)
	for _, it := range v.Items {
		id := uuid.New()
		currency(it.Unit)
		exec(`INSERT INTO assets (id, user_id, name, currency_code, amount, category, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, localUser, it.Name, it.Unit, it.Amount, it.Type, time.Now().Unix())
		if len(it.Extra) > 0 {
			b, _ := json.Marshal(it.Extra)
			exec(`INSERT INTO asset_extras (asset_id, data) VALUES (?, ?)`, id, string(b))
		}
	}
	for _, r := range v.Rates {
		currency(r.From)
		currency(r.To)
		exec(`INSERT INTO exchange_rates (user_id, from_currency, to_currency, rate) VALUES (?, ?, ?, ?)`, localUser, r.From, r.To, r.Rate)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// reply sends the data with totals in Toman ("T"), as the original script did.
func (api *API) reply(w http.ResponseWriter) {
	v, err := api.load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var rs []domain.ExchangeRate
	for _, r := range v.Rates {
		d, _ := decimal.NewFromString(r.Rate)
		rs = append(rs, domain.ExchangeRate{From: r.From, To: r.To, Rate: d})
	}
	g := exchangegraph.NewCurrencyGraph(rs)
	sums := map[string]decimal.Decimal{}
	broken := map[string]bool{}
	warnings := []string{}
	for _, it := range v.Items {
		amt, _ := decimal.NewFromString(it.Amount)
		t, err := g.Convert(amt, it.Unit, "T")
		if err != nil {
			broken[it.Type] = true
			warnings = append(warnings, it.Name+": "+err.Error())
			continue
		}
		sums[it.Type] = sums[it.Type].Add(t)
	}
	totals := map[string]any{} // null = cannot be computed
	for _, c := range categories {
		if !broken[c] {
			totals[c] = sums[c].String()
		}
	}
	var remains, usd any
	if !broken["income"] && !broken["loan"] && !broken["spending"] {
		left := sums["income"].Sub(sums["spending"].Add(sums["loan"]))
		remains = left.String()
		if u, err := g.Convert(left, "T", "USD"); err == nil {
			usd = u.String()
		} else {
			warnings = append(warnings, err.Error())
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{"items": v.Items, "rates": v.Rates,
		"totals": totals, "remains": remains, "remainsUSD": usd, "warnings": warnings})
}

// Requiring a JSON content type stops other websites from posting here.
func body(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "send application/json", http.StatusUnsupportedMediaType)
		return nil, false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "file is too large (limit 1 MB)", http.StatusBadRequest)
		return nil, false
	}
	return bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), true
}

func (api *API) store(w http.ResponseWriter, v vault) {
	if err := validate(v); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := api.save(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	api.reply(w)
}

func (api *API) putVault(w http.ResponseWriter, r *http.Request) {
	b, ok := body(w, r)
	if !ok {
		return
	}
	var v vault
	if err := json.Unmarshal(b, &v); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	api.store(w, v)
}

// importJSON accepts vault.json or exchange_rates.json and replaces that part.
func (api *API) importJSON(w http.ResponseWriter, r *http.Request) {
	b, ok := body(w, r)
	if !ok {
		return
	}
	v, err := api.load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil {
		http.Error(w, "not a valid JSON object", http.StatusBadRequest)
		return
	}
	if raw, isRates := top["rates"]; isRates && bytes.HasPrefix(raw, []byte("[")) {
		v.Rates, err = parseRates(raw)
	} else {
		v.Items, err = parseItems(b)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	api.store(w, v)
}

// In the file, [a, b, n] means 1 b = n a.
func parseRates(raw []byte) ([]rate, error) {
	var rows [][]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&rows); err != nil {
		return nil, errors.New(`"rates" must be a list of [unit, unit, number]`)
	}
	out := []rate{}
	for _, row := range rows {
		if len(row) != 3 {
			return nil, errors.New("each rate must be [unit, unit, number]")
		}
		a, ok1 := row[0].(string)
		b, ok2 := row[1].(string)
		n, ok3 := row[2].(json.Number)
		if !ok1 || !ok2 || !ok3 {
			return nil, errors.New("each rate must be [unit, unit, number]")
		}
		out = append(out, rate{From: b, To: a, Rate: n.String()})
	}
	return out, nil
}

// parseItems reads keys one by one to keep the file's order.
func parseItems(b []byte) ([]item, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	out := []item{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err := d.Decode(&fields); err != nil {
			return nil, fmt.Errorf("%v is not an item", key)
		}
		it := item{Name: key.(string)}
		var value []any
		vd := json.NewDecoder(bytes.NewReader(fields["value"]))
		vd.UseNumber()
		if vd.Decode(&value) != nil || len(value) != 2 || json.Unmarshal(fields["type"], &it.Type) != nil {
			return nil, fmt.Errorf(`%s: expected "type" and "value": [number, unit]`, it.Name)
		}
		n, _ := value[0].(json.Number)
		it.Amount = n.String()
		it.Unit, _ = value[1].(string)
		delete(fields, "type")
		delete(fields, "value")
		it.Extra = fields
		out = append(out, it)
	}
	return out, nil
}

// export writes the same formats the script reads.
func (api *API) export(w http.ResponseWriter, r *http.Request) {
	v, err := api.load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	q := func(x any) string { b, _ := json.Marshal(x); return string(b) }
	var lines []string
	name, out := "vault.json", ""
	if strings.HasSuffix(r.URL.Path, "exchange_rates.json") {
		name = "exchange_rates.json"
		for _, x := range v.Rates {
			lines = append(lines, fmt.Sprintf("[%s, %s, %s]", q(x.To), q(x.From), x.Rate))
		}
		out = `{"rates": [` + strings.Join(lines, ",") + `]}`
	} else {
		for _, it := range v.Items {
			// "type" and "value" first, as in the original file
			body := `{"type":` + q(it.Type) + `,"value":[` + it.Amount + `,` + q(it.Unit) + `]`
			keys := make([]string, 0, len(it.Extra))
			for k := range it.Extra {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				body += "," + q(k) + ":" + q(it.Extra[k])
			}
			lines = append(lines, q(it.Name)+":"+body+"}")
		}
		out = "{" + strings.Join(lines, ",") + "}"
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, []byte(out), "", "    "); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(pretty.Bytes())
}
