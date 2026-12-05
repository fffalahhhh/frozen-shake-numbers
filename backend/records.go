package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------- Revenue: one total per shop per day ----------

func (a *app) listRevenue(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	from, err := optDate(r, "from")
	if err != nil {
		return err
	}
	to, err := optDate(r, "to")
	if err != nil {
		return err
	}
	limit := 1000
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v < limit {
		limit = v
	}
	rows, err := a.db.Query(r.Context(), `
		SELECT business_date::text, amount::text, cash::text, online::text, updated_at FROM daily_revenues
		WHERE shop_id = $1 AND ($2::date IS NULL OR business_date >= $2) AND ($3::date IS NULL OR business_date <= $3)
		ORDER BY business_date DESC LIMIT $4`, sc.ID, from, to, limit)
	if err != nil {
		return err
	}
	type rev struct {
		Date      string    `json:"date"`
		Amount    string    `json:"amount"` // cash + online
		Cash      string    `json:"cash"`
		Online    string    `json:"online"`
		UpdatedAt time.Time `json:"updatedAt"`
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[rev])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"revenue": out})
}

// putRevenue upserts, so replaying it (offline sync) can never duplicate.
func (a *app) putRevenue(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	date, err := parseDate(r.PathValue("date"))
	if err != nil {
		return err
	}
	var in struct{ Cash, Online, Amount Money }
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.Cash == "" && in.Online == "" {
		in.Cash = in.Amount // {amount} from before the cash/online split (e.g. queued offline) is all cash
	}
	if in.Cash == "" && in.Online == "" {
		return invalid("Amount is required")
	}
	in.Cash, in.Online = Money(addMoney(string(in.Cash), "0")), Money(addMoney(string(in.Online), "0"))
	var amount, cash, online string
	var updatedAt time.Time
	if err := a.db.QueryRow(r.Context(), `
		INSERT INTO daily_revenues (shop_id, business_date, cash, online, updated_by) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (shop_id, business_date) DO UPDATE
			SET cash = EXCLUDED.cash, online = EXCLUDED.online, updated_by = EXCLUDED.updated_by, updated_at = now()
		RETURNING amount::text, cash::text, online::text, updated_at`, sc.ID, date, string(in.Cash), string(in.Online), sc.User.ID,
	).Scan(&amount, &cash, &online, &updatedAt); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"revenue": map[string]any{"date": date, "amount": amount, "cash": cash, "online": online, "updatedAt": updatedAt}})
}

// ---------- Expenses & partner handovers ----------
// Same shape: amount + method + date + note + a reference (category / partner) whose
// name is snapshotted on the row so history survives renames.

type txnKind struct {
	table, refTable, ref, label string
}

var (
	expenseKind  = txnKind{"expenses", "expense_categories", "category", "category"}
	handoverKind = txnKind{"partner_handovers", "partners", "partner", "partner"}
)

func (k txnKind) cols() string {
	return fmt.Sprintf(`id, business_date::text, amount::text, method, %[1]s_id, %[1]s_name, note, created_at, updated_at`, k.ref)
}

func (k txnKind) scan(row pgx.Row) (map[string]any, error) {
	var id, date, amount, method, refID, refName, note string
	var created, updated time.Time
	if err := row.Scan(&id, &date, &amount, &method, &refID, &refName, &note, &created, &updated); err != nil {
		return nil, err
	}
	return map[string]any{
		"id": id, "date": date, "amount": amount, "method": method, k.ref + "Id": refID, k.ref + "Name": refName,
		"note": note, "createdAt": created, "updatedAt": updated,
	}, nil
}

type txnInput struct {
	ID         string `json:"id"` // optional client-generated UUID = idempotency key
	Date       string `json:"date"`
	Amount     Money  `json:"amount"`
	Method     string `json:"method"` // cash (default) | online
	CategoryID string `json:"categoryId"`
	PartnerID  string `json:"partnerId"`
	Note       string `json:"note"`
}

// validate checks the input and resolves the reference's current name,
// requiring it to belong to this shop.
func (a *app) validateTxn(r *http.Request, sc shopCtx, k txnKind, in *txnInput) (refID, refName string, err error) {
	if in.ID != "" && !isUUID(in.ID) {
		return "", "", invalid("id must be a UUID")
	}
	if in.Date, err = parseDate(in.Date); err != nil {
		return
	}
	if in.Amount == "" || in.Amount.IsZero() {
		return "", "", invalid("Amount must be more than ₹0")
	}
	if in.Method == "" {
		in.Method = "cash"
	} else if in.Method != "cash" && in.Method != "online" {
		return "", "", invalid("Choose cash or online")
	}
	if in.Note, err = cleanNote(in.Note); err != nil {
		return
	}
	refID = in.CategoryID
	if k.ref == "partner" {
		refID = in.PartnerID
	}
	if !isUUID(refID) {
		return "", "", invalid("Choose a %s", k.label)
	}
	err = a.db.QueryRow(r.Context(), `SELECT name FROM `+k.refTable+` WHERE id = $1 AND shop_id = $2`, refID, sc.ID).Scan(&refName)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", invalid("Choose a %s", k.label)
	}
	return
}

func (a *app) listTxns(k txnKind) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		from, err := optDate(r, "from")
		if err != nil {
			return err
		}
		to, err := optDate(r, "to")
		if err != nil {
			return err
		}
		var refID *string
		if v := r.URL.Query().Get(k.ref + "Id"); v != "" {
			if !isUUID(v) {
				return invalid("Invalid %sId", k.ref)
			}
			refID = &v
		}
		method, err := optMethod(r)
		if err != nil {
			return err
		}
		limit := 500
		if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v < limit {
			limit = v
		}
		rows, err := a.db.Query(r.Context(), `SELECT `+k.cols()+` FROM `+k.table+`
			WHERE shop_id = $1 AND ($2::date IS NULL OR business_date >= $2) AND ($3::date IS NULL OR business_date <= $3)
				AND ($4::uuid IS NULL OR `+k.ref+`_id = $4) AND ($6::text IS NULL OR method = $6)
			ORDER BY business_date DESC, created_at DESC LIMIT $5`, sc.ID, from, to, refID, limit, method)
		if err != nil {
			return err
		}
		items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (map[string]any, error) { return k.scan(row) })
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

func (a *app) createTxn(k txnKind) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		var in txnInput
		if err := decode(w, r, &in); err != nil {
			return err
		}
		refID, refName, err := a.validateTxn(r, sc, k, &in)
		if err != nil {
			return err
		}
		var id any // nil → server generates
		if in.ID != "" {
			id = in.ID
		}
		item, err := k.scan(a.db.QueryRow(r.Context(), `
			INSERT INTO `+k.table+` (id, shop_id, business_date, amount, `+k.ref+`_id, `+k.ref+`_name, note, created_by, method)
			VALUES (COALESCE($1::uuid, gen_random_uuid()), $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (id) DO NOTHING
			RETURNING `+k.cols(), id, sc.ID, in.Date, string(in.Amount), refID, refName, in.Note, sc.User.ID, in.Method))
		if err == nil {
			return writeJSON(w, http.StatusCreated, map[string]any{"item": item})
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The id already exists: a replayed offline submission. Return the
		// stored row if it's ours; never touch another shop's row.
		item, err = k.scan(a.db.QueryRow(r.Context(), `SELECT `+k.cols()+` FROM `+k.table+` WHERE id = $1 AND shop_id = $2`, in.ID, sc.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("This id is already in use")
		} else if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{"item": item})
	}
}

func (a *app) updateTxn(k txnKind) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in txnInput
		if err := decode(w, r, &in); err != nil {
			return err
		}
		in.ID = ""
		refID, refName, err := a.validateTxn(r, sc, k, &in)
		if err != nil {
			return err
		}
		// Keep the original snapshot name unless the reference itself changed.
		item, err := k.scan(a.db.QueryRow(r.Context(), `
			UPDATE `+k.table+` SET business_date = $3, amount = $4,
				`+k.ref+`_name = CASE WHEN `+k.ref+`_id = $5 THEN `+k.ref+`_name ELSE $6 END,
				`+k.ref+`_id = $5, note = $7, method = $8, updated_at = now()
			WHERE id = $1 AND shop_id = $2
			RETURNING `+k.cols(), id, sc.ID, in.Date, string(in.Amount), refID, refName, in.Note, in.Method))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		} else if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{"item": item})
	}
}

// deleteTxn is idempotent: deleting an already-deleted row is still 204.
func (a *app) deleteTxn(k txnKind) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		if _, err := a.db.Exec(r.Context(), `DELETE FROM `+k.table+` WHERE id = $1 AND shop_id = $2`, id, sc.ID); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

// ---------- Cash counts ----------
// A log of physical cash counts. Informational only: never part of any total.

const countCols = `id, counted_at, amount::text, expected::text, note`

type cashCount struct {
	ID        string    `json:"id"`
	CountedAt time.Time `json:"countedAt"`
	Amount    string    `json:"amount"`
	Expected  *string   `json:"expected"`
	Note      string    `json:"note"`
}

func scanCount(row pgx.Row) (c cashCount, err error) {
	err = row.Scan(&c.ID, &c.CountedAt, &c.Amount, &c.Expected, &c.Note)
	return
}

type countInput struct {
	ID        string    `json:"id"` // optional client-generated UUID = idempotency key
	CountedAt time.Time `json:"countedAt"`
	Amount    Money     `json:"amount"`
	Expected  *string   `json:"expected"` // set on create only; may be negative
	Note      string    `json:"note"`
}

var signedMoneyRe = regexp.MustCompile(`^-?\d{1,10}(\.\d{1,2})?$`)

func (in *countInput) validate() (err error) {
	if in.ID != "" && !isUUID(in.ID) {
		return invalid("id must be a UUID")
	}
	if in.Amount == "" {
		return invalid("Amount is required")
	}
	if in.Expected != nil && !signedMoneyRe.MatchString(*in.Expected) {
		return invalid("Expected must be a number with at most 2 decimals")
	}
	if in.CountedAt.IsZero() {
		in.CountedAt = time.Now()
	}
	in.Note, err = cleanNote(in.Note)
	return
}

func (a *app) listCounts(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	limit := 500
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v < limit {
		limit = v
	}
	rows, err := a.db.Query(r.Context(), `SELECT `+countCols+` FROM cash_counts WHERE shop_id = $1 ORDER BY counted_at DESC LIMIT $2`, sc.ID, limit)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (cashCount, error) { return scanCount(row) })
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// createCount is idempotent on a client-supplied id, like createTxn.
func (a *app) createCount(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	var in countInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if err := in.validate(); err != nil {
		return err
	}
	var id any // nil → server generates
	if in.ID != "" {
		id = in.ID
	}
	item, err := scanCount(a.db.QueryRow(r.Context(), `
		INSERT INTO cash_counts (id, shop_id, counted_at, amount, note, created_by, expected)
		VALUES (COALESCE($1::uuid, gen_random_uuid()), $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING
		RETURNING `+countCols, id, sc.ID, in.CountedAt, string(in.Amount), in.Note, sc.User.ID, in.Expected))
	if err == nil {
		return writeJSON(w, http.StatusCreated, map[string]any{"item": item})
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	item, err = scanCount(a.db.QueryRow(r.Context(), `SELECT `+countCols+` FROM cash_counts WHERE id = $1 AND shop_id = $2`, in.ID, sc.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return conflict("This id is already in use")
	} else if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

func (a *app) updateCount(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var in countInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	in.ID = ""
	if err := in.validate(); err != nil {
		return err
	}
	item, err := scanCount(a.db.QueryRow(r.Context(), `
		UPDATE cash_counts SET counted_at = $3, amount = $4, note = $5, updated_at = now()
		WHERE id = $1 AND shop_id = $2 RETURNING `+countCols, id, sc.ID, in.CountedAt, string(in.Amount), in.Note))
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	} else if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

// deleteCount is idempotent: deleting an already-deleted row is still 204.
func (a *app) deleteCount(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if _, err := a.db.Exec(r.Context(), `DELETE FROM cash_counts WHERE id = $1 AND shop_id = $2`, id, sc.ID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---------- Categories & partners ----------
// Never hard-deleted: DELETE deactivates, so historical rows keep their FK.

func (a *app) listCategories(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	rows, err := a.db.Query(r.Context(), `
		SELECT id, name, is_default, active, is_salary, due_amount::text, due_day, due_ignored::text FROM expense_categories
		WHERE shop_id = $1 ORDER BY sort_order, created_at`, sc.ID)
	if err != nil {
		return err
	}
	type cat struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		IsDefault  bool    `json:"isDefault"`
		Active     bool    `json:"active"`
		IsSalary   bool    `json:"isSalary"`
		DueAmount  *string `json:"dueAmount"`
		DueDay     *int32  `json:"dueDay"`
		DueIgnored *string `json:"dueIgnored"`
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[cat])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"categories": out})
}

// putCategorySalary marks whether a category's expenses are staff salaries
// ({isSalary}), for the Home salary reminders and the Sheets mirror.
func (a *app) putCategorySalary(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var in struct{ IsSalary bool }
	if err := decode(w, r, &in); err != nil {
		return err
	}
	tag, err := a.db.Exec(r.Context(), `UPDATE expense_categories SET is_salary = $3 WHERE id = $1 AND shop_id = $2`, id, sc.ID, in.IsSalary)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// putDue sets a category's monthly due or a staff member's salary ({amount, day}),
// or clears it ({amount: null}).
func (a *app) putDue(table string) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in struct {
			Amount *Money
			Day    *int
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		var amount any // nil clears the due
		if in.Amount != nil {
			if in.Amount.IsZero() {
				return invalid("Amount must be more than ₹0")
			}
			if in.Day == nil || *in.Day < 1 || *in.Day > 31 {
				return invalid("Due day must be 1–31")
			}
			amount = string(*in.Amount)
		} else {
			in.Day = nil
		}
		tag, err := a.db.Exec(r.Context(), `UPDATE `+table+` SET due_amount = $3, due_day = $4 WHERE id = $1 AND shop_id = $2`,
			id, sc.ID, amount, in.Day)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

// ignoreDue hides a due or salary on Home for one month ({month: "YYYY-MM-DD"},
// stored as that month's first day), or un-hides it ({month: null}).
func (a *app) ignoreDue(table string) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in struct{ Month *string }
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if in.Month != nil {
			if _, err := parseDate(*in.Month); err != nil {
				return err
			}
		}
		tag, err := a.db.Exec(r.Context(), `UPDATE `+table+` SET due_ignored = date_trunc('month', $3::date)::date WHERE id = $1 AND shop_id = $2`,
			id, sc.ID, in.Month)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

// ---------- Staff leave ----------
// Staff are available by default; a row in staff_leaves marks one day off.

func (a *app) listStaff(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	rows, err := a.db.Query(r.Context(), `SELECT id, name, active, due_amount::text, due_day, due_ignored::text FROM staff WHERE shop_id = $1 ORDER BY sort_order, created_at`, sc.ID)
	if err != nil {
		return err
	}
	type staff struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		Active     bool    `json:"active"`
		DueAmount  *string `json:"dueAmount"`
		DueDay     *int32  `json:"dueDay"`
		DueIgnored *string `json:"dueIgnored"`
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[staff])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"staff": out})
}

func (a *app) listLeaves(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	from, err := optDate(r, "from")
	if err != nil {
		return err
	}
	to, err := optDate(r, "to")
	if err != nil {
		return err
	}
	rows, err := a.db.Query(r.Context(), `
		SELECT staff_id, leave_date::text, note FROM staff_leaves
		WHERE shop_id = $1 AND ($2::date IS NULL OR leave_date >= $2) AND ($3::date IS NULL OR leave_date <= $3)
		ORDER BY leave_date DESC LIMIT 1000`, sc.ID, from, to)
	if err != nil {
		return err
	}
	type leave struct {
		StaffID string `json:"staffId"`
		Date    string `json:"date"`
		Note    string `json:"note"`
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[leave])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"leaves": out})
}

// putLeave marks a staff member off on a date (upsert, so retries are safe).
func (a *app) putLeave(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	date, err := parseDate(r.PathValue("date"))
	if err != nil {
		return err
	}
	var in struct{ Note string }
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.Note, err = cleanNote(in.Note); err != nil {
		return err
	}
	tag, err := a.db.Exec(r.Context(), `
		INSERT INTO staff_leaves (shop_id, staff_id, leave_date, note, created_by)
		SELECT shop_id, id, $3, $4, $5 FROM staff WHERE id = $1 AND shop_id = $2
		ON CONFLICT (staff_id, leave_date) DO UPDATE SET note = EXCLUDED.note`, id, sc.ID, date, in.Note, sc.User.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// deleteLeave is idempotent: the staff member is simply available that day.
func (a *app) deleteLeave(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	date, err := parseDate(r.PathValue("date"))
	if err != nil {
		return err
	}
	if _, err := a.db.Exec(r.Context(), `DELETE FROM staff_leaves WHERE staff_id = $1 AND leave_date = $2 AND shop_id = $3`, id, date, sc.ID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// listPartners includes each partner's handover total, optionally within ?from=&to= and ?method=.
func (a *app) listPartners(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	from, err := optDate(r, "from")
	if err != nil {
		return err
	}
	to, err := optDate(r, "to")
	if err != nil {
		return err
	}
	method, err := optMethod(r)
	if err != nil {
		return err
	}
	rows, err := a.db.Query(r.Context(), `
		SELECT p.id, p.name, p.active, COALESCE(sum(h.amount), 0)::text, count(h.id)
		FROM partners p
		LEFT JOIN partner_handovers h ON h.shop_id = p.shop_id AND h.partner_id = p.id
			AND ($2::date IS NULL OR h.business_date >= $2) AND ($3::date IS NULL OR h.business_date <= $3)
			AND ($4::text IS NULL OR h.method = $4)
		WHERE p.shop_id = $1
		GROUP BY p.id ORDER BY p.sort_order, p.created_at`, sc.ID, from, to, method)
	if err != nil {
		return err
	}
	type partner struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		Active        bool   `json:"active"`
		TotalHandover string `json:"totalHandedOver"`
		HandoverCount int64  `json:"handoverCount"`
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[partner])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"partners": out})
}

func (a *app) createNamed(table, label string) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		var in struct{ Name string }
		if err := decode(w, r, &in); err != nil {
			return err
		}
		name, err := cleanName(in.Name, label)
		if err != nil {
			return err
		}
		var id string
		if err := a.db.QueryRow(r.Context(), `
			INSERT INTO `+table+` (shop_id, name, sort_order)
			VALUES ($1, $2, (SELECT COALESCE(max(sort_order), 0) + 1 FROM `+table+` WHERE shop_id = $1))
			RETURNING id`, sc.ID, name).Scan(&id); err != nil {
			return err
		}
		return writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": name, "active": true})
	}
}

func (a *app) updateNamed(table, label string) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in struct {
			Name   *string
			Active *bool
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if in.Name != nil {
			n, err := cleanName(*in.Name, label)
			if err != nil {
				return err
			}
			in.Name = &n
		}
		var name string
		var active bool
		err = a.db.QueryRow(r.Context(), `
			UPDATE `+table+` SET name = COALESCE($3, name), active = COALESCE($4, active)
			WHERE id = $1 AND shop_id = $2 RETURNING name, active`, id, sc.ID, in.Name, in.Active).Scan(&name, &active)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		} else if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": name, "active": active})
	}
}

func (a *app) deactivateNamed(table string) func(http.ResponseWriter, *http.Request, shopCtx) error {
	return func(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		tag, err := a.db.Exec(r.Context(), `UPDATE `+table+` SET active = false WHERE id = $1 AND shop_id = $2`, id, sc.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

// ---------- Summary & history ----------
// Cash in hand is a running, all-time balance: every revenue minus every
// expense minus every partner handover (handovers are not expenses). A day's
// entries are still dated, but a day isn't expected to balance on its own.
// Passing a method (cash / online) restricts every figure to that side: the
// revenue's cash or online part, and only entries paid that way.

// revenueCol picks the revenue column for method $n (NULL = both).
func revenueCol(n int) string {
	return fmt.Sprintf(`CASE $%[1]d::text WHEN 'cash' THEN cash WHEN 'online' THEN online ELSE amount END`, n)
}

type totals struct {
	Revenue    string `json:"revenue"`
	Expenses   string `json:"expenses"`
	Handovers  string `json:"handovers"`
	CashInHand string `json:"cashInHand"`
}

// totalsBefore sums everything dated before `before` (nil = all time) paid by
// `method` (nil = both) and returns the earliest date with any activity.
func (a *app) totalsBefore(ctx context.Context, shopID string, before, method *string) (t totals, since *string, err error) {
	err = a.db.QueryRow(ctx, `
		SELECT r::text, e::text, h::text, (r - e - h)::text, first::text FROM (SELECT
			(SELECT COALESCE(sum(`+revenueCol(3)+`), 0.00) FROM daily_revenues WHERE shop_id = $1 AND ($2::date IS NULL OR business_date < $2)) r,
			(SELECT COALESCE(sum(amount), 0.00) FROM expenses WHERE shop_id = $1 AND ($2::date IS NULL OR business_date < $2) AND ($3::text IS NULL OR method = $3)) e,
			(SELECT COALESCE(sum(amount), 0.00) FROM partner_handovers WHERE shop_id = $1 AND ($2::date IS NULL OR business_date < $2) AND ($3::text IS NULL OR method = $3)) h,
			LEAST((SELECT min(business_date) FROM daily_revenues WHERE shop_id = $1),
				(SELECT min(business_date) FROM expenses WHERE shop_id = $1),
				(SELECT min(business_date) FROM partner_handovers WHERE shop_id = $1)) first
		) x`, shopID, before, method).Scan(&t.Revenue, &t.Expenses, &t.Handovers, &t.CashInHand, &since)
	return
}

// summary: all-time totals for the shop, overall and per method.
func (a *app) summary(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	t, since, err := a.totalsBefore(r.Context(), sc.ID, nil, nil)
	if err != nil {
		return err
	}
	out := map[string]any{"summary": t, "since": since}
	for _, m := range []string{"cash", "online"} {
		if out[m], _, err = a.totalsBefore(r.Context(), sc.ID, nil, &m); err != nil {
			return err
		}
	}
	return writeJSON(w, http.StatusOK, out)
}

type dayRow struct {
	Date      string `json:"date"`
	Revenue   string `json:"revenue"`
	Expenses  string `json:"expenses"`
	Handovers string `json:"handovers"`
	Net       string `json:"net"`     // revenue − expenses − handovers for that day
	Balance   string `json:"balance"` // cash in hand at the end of that day (running total)
}

// history returns one row per date that has any activity in [from, to],
// optionally only for ?method=cash|online.
func (a *app) history(w http.ResponseWriter, r *http.Request, sc shopCtx) error {
	from, err := parseDate(r.URL.Query().Get("from"))
	if err != nil {
		return invalid("from: Date must be YYYY-MM-DD")
	}
	to, err := parseDate(r.URL.Query().Get("to"))
	if err != nil {
		return invalid("to: Date must be YYYY-MM-DD")
	}
	method, err := optMethod(r)
	if err != nil {
		return err
	}
	days, opening, err := a.historyDays(r.Context(), sc.ID, from, to, method)
	if err != nil {
		return err
	}
	var rev, exp, ho, net string
	for _, d := range days {
		rev, exp, ho, net = addMoney(rev, d.Revenue), addMoney(exp, d.Expenses), addMoney(ho, d.Handovers), addMoney(net, d.Net)
	}
	if days == nil {
		days = []dayRow{}
	}
	return writeJSON(w, http.StatusOK, map[string]any{"days": days, "totals": map[string]string{
		"revenue": addMoney(rev, "0"), "expenses": addMoney(exp, "0"), "handovers": addMoney(ho, "0"),
		"net": addMoney(net, "0"), "openingBalance": addMoney(opening, "0"), "closingBalance": addMoney(opening, net),
	}})
}

// historyDays returns each active date in [from, to], newest first, and the
// balance carried in from before `from`.
func (a *app) historyDays(ctx context.Context, shopID, from, to string, method *string) ([]dayRow, string, error) {
	before, _, err := a.totalsBefore(ctx, shopID, &from, method)
	if err != nil {
		return nil, "", err
	}
	opening := before.CashInHand
	rows, err := a.db.Query(ctx, `
		WITH rev AS (
			SELECT business_date d, `+revenueCol(5)+` amount FROM daily_revenues
			WHERE shop_id = $1 AND business_date BETWEEN $2 AND $3 AND ($5::text IS NULL OR `+revenueCol(5)+` > 0)
		), exp AS (
			SELECT business_date d, sum(amount) amount FROM expenses
			WHERE shop_id = $1 AND business_date BETWEEN $2 AND $3 AND ($5::text IS NULL OR method = $5) GROUP BY 1
		), ho AS (
			SELECT business_date d, sum(amount) amount FROM partner_handovers
			WHERE shop_id = $1 AND business_date BETWEEN $2 AND $3 AND ($5::text IS NULL OR method = $5) GROUP BY 1
		), t AS (
			SELECT d, COALESCE(rev.amount, 0.00) r, COALESCE(exp.amount, 0.00) e, COALESCE(ho.amount, 0.00) h
			FROM rev FULL JOIN exp USING (d) FULL JOIN ho USING (d)
		)
		SELECT d::text, r::text, e::text, h::text, (r - e - h)::text,
			($4::numeric + sum(r - e - h) OVER (ORDER BY d))::text
		FROM t ORDER BY d DESC`, shopID, from, to, opening, method)
	if err != nil {
		return nil, "", err
	}
	days, err := pgx.CollectRows(rows, pgx.RowToStructByPos[dayRow])
	return days, opening, err
}

// addMoney adds two decimal strings exactly (big.Rat, no float rounding).
func addMoney(x, y string) string {
	a, b := new(big.Rat), new(big.Rat)
	if _, ok := a.SetString(x); !ok {
		a.SetInt64(0)
	}
	if _, ok := b.SetString(y); !ok {
		b.SetInt64(0)
	}
	return a.Add(a, b).FloatString(2)
}
