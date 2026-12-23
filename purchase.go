package target

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// The types in this file give online orders and in-store receipts one shape, with amounts as plain
// numbers and names as plain text, for programs that don't want to learn Target's two formats.

// Kinds of purchase.
const (
	KindOnline = "online"
	KindStore  = "store"
)

// Summary is an order history entry. History entries carry no prices, and an in-store entry may
// list fewer items than its receipt.
type Summary struct {
	ID        string        `json:"id" jsonschema:"order number (online) or receipt id (in store)"`
	Kind      string        `json:"kind" jsonschema:"online or store"`
	PlacedAt  string        `json:"placed_at" jsonschema:"when it was placed, RFC 3339 as Target sent it"`
	Date      string        `json:"date" jsonschema:"the day it was placed, YYYY-MM-DD in the local time zone"`
	Total     float64       `json:"total" jsonschema:"grand total in dollars"`
	OrderType string        `json:"order_type,omitempty" jsonschema:"Target's order type, e.g. Sales or STORES"`
	Items     []SummaryItem `json:"items"`

	entry *OrderSummary // the history entry it was made from, for PurchaseOf
}

// SummaryItem is an item of a Summary.
type SummaryItem struct {
	TCIN     string  `json:"tcin,omitempty" jsonschema:"Target's item number"`
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity"`
}

// Purchase is an online order or in-store receipt with its items, payments and, for an online
// order, its charges.
type Purchase struct {
	ID          string         `json:"id" jsonschema:"order number (online) or receipt id (in store)"`
	Kind        string         `json:"kind" jsonschema:"online or store"`
	PlacedAt    string         `json:"placed_at" jsonschema:"when it was placed, RFC 3339 as Target sent it"`
	Date        string         `json:"date" jsonschema:"the day it was placed, YYYY-MM-DD in the local time zone"`
	StoreID     string         `json:"store_id,omitempty" jsonschema:"Target store number (in store)"`
	Total       float64        `json:"total" jsonschema:"grand total in dollars"`
	Subtotal    float64        `json:"subtotal" jsonschema:"item prices before order discounts and tax"`
	Tax         float64        `json:"tax"`
	CardCharged float64        `json:"card_charged" jsonschema:"what was charged to cards or accounts: the total less gift cards, coupons and after-total discounts"`
	Items       []PurchaseItem `json:"items"`
	Payments    []Payment      `json:"payments"`
	Charges     []Charge       `json:"charges,omitempty" jsonschema:"online orders: one per card charge (invoice), oldest first; an order shipped in parts can be charged once per shipment"`
}

// PurchaseItem is an item line of a Purchase. Cancelled lines are left out.
type PurchaseItem struct {
	TCIN           string  `json:"tcin,omitempty" jsonschema:"Target's item number"`
	Name           string  `json:"name"`
	Quantity       float64 `json:"quantity"`
	UnitPrice      float64 `json:"unit_price"`
	Price          float64 `json:"price" jsonschema:"unit price times quantity, before order discounts and tax"`
	ProductType    string  `json:"product_type,omitempty" jsonschema:"Target's category, e.g. GROCERY"`
	ProductSubtype string  `json:"product_subtype,omitempty"`
}

// Payment is a tender of a Purchase or Charge.
type Payment struct {
	Type    string  `json:"type" jsonschema:"Target's tender type, e.g. TARGETDEBIT, VISA, MANUFACTURERCOUPON"`
	SubType string  `json:"sub_type,omitempty"`
	Name    string  `json:"name,omitempty" jsonschema:"the tender's name as target.com shows it"`
	Amount  float64 `json:"amount"`
	Card    bool    `json:"card" jsonschema:"charged to a card or account (not a gift card, coupon or discount)"`
}

// Charge is one invoice of an online order: one card charge.
type Charge struct {
	InvoiceID   string       `json:"invoice_id"`
	ChargedAt   string       `json:"charged_at" jsonschema:"RFC 3339 as Target sent it"`
	Date        string       `json:"date" jsonschema:"YYYY-MM-DD in the local time zone"`
	Total       float64      `json:"total" jsonschema:"invoice total, including what coupons and gift cards paid"`
	CardCharged float64      `json:"card_charged"`
	Payments    []Payment    `json:"payments"`
	Lines       []ChargeLine `json:"lines"`
}

// ChargeLine is a line of a Charge.
type ChargeLine struct {
	TCIN           string  `json:"tcin,omitempty"`
	Name           string  `json:"name"`
	Quantity       float64 `json:"quantity"`
	Amount         float64 `json:"amount" jsonschema:"what the line cost: after its discounts, with its shipping and tax; a charge's amounts add up to its total"`
	Fee            bool    `json:"fee,omitempty" jsonschema:"not an item of the order, e.g. the bag fee (PAPER_BAG)"`
	ProductType    string  `json:"product_type,omitempty" jsonschema:"Target's category, from the order's line for the same item"`
	ProductSubtype string  `json:"product_subtype,omitempty"`
}

// IsReceiptID reports whether id is an in-store receipt id (digit groups joined by dashes) rather
// than an online order number (digits).
func IsReceiptID(id string) bool { return strings.Contains(id, "-") }

// SummaryOf converts a history entry.
func SummaryOf(s OrderSummary) Summary {
	kind := KindOnline
	if s.OrderNumber == "" && s.StoreReceiptID != "" {
		kind = KindStore
	}
	placed, day := times(s.Date())
	out := Summary{ID: s.ID(), Kind: kind, PlacedAt: placed, Date: day, Total: roundCents(float64(s.Summary.GrandTotal)), OrderType: s.OrderType, Items: []SummaryItem{}, entry: &s}
	for _, line := range s.Lines() {
		out.Items = append(out.Items, SummaryItem{TCIN: line.Item.TCIN, Name: line.Item.Name(), Quantity: line.Qty()})
	}
	return out
}

// PurchaseFromStore converts an in-store receipt.
func PurchaseFromStore(s *StoreOrder) *Purchase {
	return purchaseFromStore(s, nil)
}

// PurchaseFromOnline converts an online order and the invoices of its charges (none if it hasn't
// been charged yet, or they weren't read). CardCharged adds up what the invoices charged to cards;
// without invoices it's the total less what gift cards paid.
func PurchaseFromOnline(o *OnlineOrder, invoices []*Invoice) *Purchase {
	return purchaseFromOnline(o, invoices, nil)
}

// purchaseFromStore converts a receipt; h, if not nil, is its history entry (see PurchaseOptions.History).
func purchaseFromStore(s *StoreOrder, h *OrderSummary) *Purchase {
	if h == nil {
		h = &OrderSummary{}
	}
	placed, day := times(cmp.Or(s.OrderPurchaseDate, h.Date()))
	p := &Purchase{
		ID: cmp.Or(s.StoreReceiptID, h.ID()), Kind: KindStore, PlacedAt: placed, Date: day, StoreID: cmp.Or(s.StoreID, h.StoreID),
		Total:    roundCents(cmp.Or(float64(s.GrandTotal), float64(s.Summary.GrandTotal), float64(h.Summary.GrandTotal))),
		Subtotal: roundCents(float64(s.Summary.TotalProductPrice)),
		Tax:      roundCents(float64(s.Summary.TotalTaxes)),
		Items:    purchaseItems(s.OrderLines, lineNames(h.Lines())),
		Payments: payments(s.PaymentTransactions),
	}
	p.CardCharged = cardCharged(p.Payments, p.Total)
	return p
}

// purchaseFromOnline converts an online order; h, if not nil, is its history entry (see
// PurchaseOptions.History).
func purchaseFromOnline(o *OnlineOrder, invoices []*Invoice, h *OrderSummary) *Purchase {
	if h == nil {
		h = &OrderSummary{}
	}
	historyLines := h.Lines()
	lines := o.Lines()
	if len(lines) == 0 {
		lines = historyLines
	}
	historyNames := lineNames(historyLines)
	placed, day := times(cmp.Or(o.OrderDate, h.Date()))
	p := &Purchase{
		ID: cmp.Or(o.OrderNumber, h.ID()), Kind: KindOnline, PlacedAt: placed, Date: day,
		Total:    onlineTotal(o, h),
		Subtotal: roundCents(float64(o.Summary.TotalProductPrice)),
		Tax:      roundCents(float64(o.Summary.TotalTaxes)),
		Items:    purchaseItems(lines, historyNames),
		Payments: payments(o.Payments),
	}
	p.CardCharged = totalLessNonCard(p.Payments, p.Total)
	if len(invoices) == 0 {
		return p
	}

	names := lineNames(lines)
	for tcin, name := range historyNames {
		if names[tcin] == "" {
			names[tcin] = name
		}
	}
	orderLines := map[string]OrderLine{}
	for _, line := range lines {
		if line.OrderLineKey != "" {
			orderLines[line.OrderLineKey] = line
		}
	}
	// What the invoices charged is what the bank saw; the order's payments can leave a tender out.
	card := 0.0
	for _, inv := range invoices {
		charge := chargeFrom(inv, orderLines, names)
		card += charge.CardCharged
		p.Charges = append(p.Charges, charge)
	}
	p.CardCharged = roundCents(card)
	return p
}

// chargeFrom converts the invoice of one charge. Invoice lines carry only an item's TCIN and name
// (sometimes not even the name): orderLines, the order's lines by key, give the rest, and names,
// item names by TCIN, name a line sent without one. A line whose key isn't on the order is a fee.
func chargeFrom(inv *Invoice, orderLines map[string]OrderLine, names map[string]string) Charge {
	chargedAt, day := times(inv.Date)
	charge := Charge{InvoiceID: inv.ID, ChargedAt: chargedAt, Date: day, Total: roundCents(float64(inv.TotalAmount)), Payments: []Payment{}, Lines: []ChargeLine{}}
	for _, t := range inv.Payments {
		charge.Payments = append(charge.Payments, Payment{Type: t.Type, SubType: t.SubType, Name: t.SubTypeValue, Amount: roundCents(float64(t.TotalCharged)), Card: t.IsCard()})
	}
	charge.CardCharged = cardCharged(charge.Payments, charge.Total)

	// Target can split an order line over several invoice lines, each repeating the line's
	// quantity: the parts are merged into one ChargeLine (at[key] is its index), whose quantity is
	// worked out from the parts' (parts[i]) once all are seen.
	at, parts := map[string]int{}, map[int][]float64{}
	for _, l := range inv.Lines {
		name := cmp.Or(l.Item.Name(), names[l.Item.TCIN])
		amount := roundCents(float64(l.EffectiveAmount))
		if i, seen := at[l.OrderLineKey]; seen {
			merged := &charge.Lines[i]
			merged.Amount = roundCents(merged.Amount + amount)
			merged.Name = cmp.Or(merged.Name, name)
			parts[i] = append(parts[i], l.Quantity)
			continue
		}
		orderLine, onOrder := orderLines[l.OrderLineKey]
		if onOrder {
			at[l.OrderLineKey] = len(charge.Lines)
			parts[len(charge.Lines)] = []float64{l.Quantity}
		}
		class := orderLine.Item.ProductClassification
		charge.Lines = append(charge.Lines, ChargeLine{
			TCIN: l.Item.TCIN, Name: name, Quantity: l.Quantity, Amount: amount,
			Fee:         len(orderLines) > 0 && !onOrder,
			ProductType: class.ProductTypeName, ProductSubtype: class.ProductSubtypeName,
		})
	}
	for key, i := range at {
		charge.Lines[i].Quantity = partsQuantity(parts[i], orderLines[key].Qty())
	}
	return charge
}

// Purchase fetches one order or receipt by id. For an online order it also reads the invoice of
// every charge: two requests plus one per charge, where a receipt takes one.
func (c *Client) Purchase(ctx context.Context, id string) (*Purchase, error) {
	return ReadPurchase(ctx, c, id, PurchaseOptions{})
}

// PurchaseOf fetches the order or receipt a Summary lists, like Purchase, but with the history entry
// the Summary was made from (see PurchaseOptions.History), which names items Target sent without a
// name. For a Summary not made by Summaries or SummaryOf, it's Purchase(ctx, s.ID).
func (c *Client) PurchaseOf(ctx context.Context, s Summary) (*Purchase, error) {
	return ReadPurchase(ctx, c, s.ID, PurchaseOptions{History: s.entry})
}

// PurchaseReader is what ReadPurchase reads from: a Client, or a stand-in in tests.
type PurchaseReader interface {
	OnlineOrder(ctx context.Context, orderNumber string) (*OnlineOrder, error)
	StoreOrder(ctx context.Context, receiptID string) (*StoreOrder, error)
	Invoices(ctx context.Context, orderNumber string) (*InvoiceList, error)
	Invoice(ctx context.Context, orderNumber, invoiceID string) (*Invoice, error)
}

// PurchaseOptions adjusts ReadPurchase.
type PurchaseOptions struct {
	// History is the purchase's entry in the order history, if the caller has it. Target sometimes
	// sends an order or receipt line without its catalog fields while the history entry still has
	// them: such an item is named from the entry's line with the same TCIN. The entry also stands in
	// for an id, date or total the details lack, and for the lines of an online order sent without any.
	History *OrderSummary
	// SkipWholeInvoice leaves out the invoice of an online order charged once for exactly its total,
	// saving a request: such an invoice doesn't change what was charged. The order then has no
	// Charges, as if not charged yet, and CardCharged comes from the order. Any other charge is read,
	// because it does change it: a bag fee the order total leaves out, a coupon, or a first shipment
	// charged alone.
	SkipWholeInvoice bool
}

// ReadPurchase fetches one order or receipt by id. A receipt takes one request. An online order
// takes two (the order and its list of invoices) plus one per charge read (see PurchaseOptions).
func ReadPurchase(ctx context.Context, r PurchaseReader, id string, opts PurchaseOptions) (*Purchase, error) {
	if IsReceiptID(id) {
		receipt, err := r.StoreOrder(ctx, id)
		if err != nil {
			return nil, err
		}
		receipt.StoreReceiptID = cmp.Or(receipt.StoreReceiptID, id)
		return purchaseFromStore(receipt, opts.History), nil
	}
	order, err := r.OnlineOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	number := cmp.Or(order.OrderNumber, id)
	order.OrderNumber = number
	list, err := r.Invoices(ctx, number)
	if err != nil {
		return nil, fmt.Errorf("reading the invoices of order %s: %w", number, err)
	}
	charges := list.Charges()
	if opts.SkipWholeInvoice && len(charges) == 1 && roundCents(float64(charges[0].Amount)) == onlineTotal(order, opts.History) {
		charges = nil
	}
	var invoices []*Invoice
	for _, charge := range charges {
		invoice, err := r.Invoice(ctx, number, charge.ID)
		if err != nil {
			return nil, fmt.Errorf("reading invoice %s of order %s: %w", charge.ID, number, err)
		}
		invoices = append(invoices, invoice)
	}
	return purchaseFromOnline(order, invoices, opts.History), nil
}

// ListOptions selects orders for Summaries.
type ListOptions struct {
	Since time.Time // placed at or after (required)
	Until time.Time // placed before; zero for no end
	// Kinds is KindOnline, KindStore or both (the default).
	Kinds []string
	// MaxPages caps the history pages read per kind (10 orders a page); default 10.
	MaxPages int
}

// Summaries lists the orders placed in the chosen period, newest first. It reads one history
// page per 10 orders of each kind. complete is false if it stopped at MaxPages.
func (c *Client) Summaries(ctx context.Context, opts ListOptions) ([]Summary, bool, error) {
	kinds := opts.Kinds
	if len(kinds) == 0 {
		kinds = []string{KindOnline, KindStore}
	}
	maxPages := cmp.Or(opts.MaxPages, 10)
	var out []Summary
	complete := true
	for _, kind := range kinds {
		purchaseType := map[string]string{KindOnline: PurchaseOnline, KindStore: PurchaseStore}[kind]
		if purchaseType == "" {
			return nil, false, fmt.Errorf("target: unknown kind %q (online or store)", kind)
		}
		entries, done, err := HistorySince(ctx, c, purchaseType, opts.Since, 10, maxPages)
		if err != nil {
			return nil, false, fmt.Errorf("listing %s orders: %w", kind, err)
		}
		complete = complete && done
		for _, e := range entries {
			placed := ParseTime(e.Date())
			if e.ID() == "" || placed.Before(opts.Since) || (!opts.Until.IsZero() && !placed.Before(opts.Until)) {
				continue
			}
			out = append(out, SummaryOf(e))
		}
	}
	slices.SortStableFunc(out, func(a, b Summary) int {
		return ParseTime(b.PlacedAt).Compare(ParseTime(a.PlacedAt))
	})
	return out, complete, nil
}

// onlineTotal is an online order's grand total, or its history entry's if the order has none.
func onlineTotal(o *OnlineOrder, h *OrderSummary) float64 {
	total := float64(o.Summary.GrandTotal)
	if total == 0 && h != nil {
		total = float64(h.Summary.GrandTotal)
	}
	return roundCents(total)
}

// lineNames maps the TCINs of lines that have a name to that name.
func lineNames(lines []OrderLine) map[string]string {
	names := map[string]string{}
	for _, line := range lines {
		if name := line.Item.Name(); name != "" && line.Item.TCIN != "" {
			names[line.Item.TCIN] = name
		}
	}
	return names
}

// purchaseItems converts the lines Target didn't cancel. A line sent without its name takes the
// name in names for its TCIN, if any; otherwise its name stays empty.
func purchaseItems(lines []OrderLine, names map[string]string) []PurchaseItem {
	items := []PurchaseItem{}
	for _, line := range lines {
		qty := line.Qty()
		if qty == 0 {
			continue
		}
		unit := float64(line.Item.UnitPrice)
		name := line.Item.Name()
		if name == "" {
			name = names[line.Item.TCIN]
		}
		items = append(items, PurchaseItem{
			TCIN: line.Item.TCIN, Name: name, Quantity: qty,
			UnitPrice: roundCents(unit), Price: roundCents(unit * qty),
			ProductType:    line.Item.ProductClassification.ProductTypeName,
			ProductSubtype: line.Item.ProductClassification.ProductSubtypeName,
		})
	}
	return items
}

func payments(tenders []PaymentTransaction) []Payment {
	out := []Payment{}
	for _, t := range tenders {
		out = append(out, Payment{Type: t.PaymentType, SubType: t.SubType(), Name: t.DisplayName(), Amount: roundCents(float64(t.Amount)), Card: t.IsCard()})
	}
	return out
}

// cardCharged adds up the card tenders. With no tender amounts listed it's the total: missing
// payment details aren't a sign that nothing was charged.
func cardCharged(tenders []Payment, total float64) float64 {
	card, listed := 0.0, false
	for _, t := range tenders {
		listed = listed || t.Amount != 0
		if t.Card {
			card += t.Amount
		}
	}
	if !listed {
		return total
	}
	return roundCents(card)
}

// totalLessNonCard is what an online order charged to cards: the total less what gift cards and other
// non-card tenders paid. The card amounts aren't added up because Target lists them net of later
// refunds: a bag fee refunded days after the charge leaves them below what the bank was charged.
func totalLessNonCard(tenders []Payment, total float64) float64 {
	other := 0.0
	for _, t := range tenders {
		if !t.Card {
			other += t.Amount
		}
	}
	return max(0, roundCents(total-other))
}

// times returns a Target timestamp as RFC 3339 and as the local calendar day, or "" if unreadable.
func times(s string) (string, string) {
	t := ParseTime(s)
	if t.IsZero() {
		return s, ""
	}
	return t.Format(time.RFC3339), t.In(time.Local).Format("2006-01-02")
}

func roundCents(v float64) float64 {
	return math.Round(v*100) / 100
}

// partsQuantity is the quantity of an order line Target split over several invoice lines. The parts
// seen so far each repeat the order line's quantity (ordered), which then counts once; parts with
// quantities of their own add up.
func partsQuantity(parts []float64, ordered float64) float64 {
	if len(parts) == 1 {
		return parts[0]
	}
	sum, repeated := 0.0, true
	for _, q := range parts {
		sum += q
		repeated = repeated && q == ordered
	}
	if repeated {
		return ordered
	}
	return sum
}
