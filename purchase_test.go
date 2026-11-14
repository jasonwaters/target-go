package target

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeHistory struct {
	pages []*OrderHistoryResponse
	calls []int
}

func (f *fakeHistory) OrderHistory(_ context.Context, _ string, page, _ int) (*OrderHistoryResponse, error) {
	f.calls = append(f.calls, page)
	if page > len(f.pages) {
		return &OrderHistoryResponse{}, nil
	}
	return f.pages[page-1], nil
}

func historyPage(totalPages int, dates ...string) *OrderHistoryResponse {
	resp := &OrderHistoryResponse{TotalPages: totalPages}
	for i, d := range dates {
		resp.Orders = append(resp.Orders, OrderSummary{OrderNumber: fmt.Sprintf("9120%s%d", d[5:7]+d[8:10], i), OrderDate: d})
	}
	return resp
}

func TestHistorySince(t *testing.T) {
	ctx := context.Background()
	since := time.Date(2026, 9, 9, 0, 0, 0, 0, time.UTC)

	f := &fakeHistory{pages: []*OrderHistoryResponse{
		historyPage(5, "2026-10-01", "2026-09-25"),
		historyPage(5, "2026-09-12", "2026-09-01"), // reaches back past since: stop here
		historyPage(5, "2026-08-20", "2026-08-10"),
	}}
	orders, complete, err := HistorySince(ctx, f, PurchaseOnline, since, 2, 10)
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Equal(t, []int{1, 2}, f.calls)
	assert.Len(t, orders, 4, "the last page is returned whole")

	f = &fakeHistory{pages: []*OrderHistoryResponse{historyPage(5, "2026-10-01", "2026-09-30"), historyPage(5, "2026-09-29", "2026-09-28")}}
	_, complete, err = HistorySince(ctx, f, PurchaseOnline, since, 2, 2)
	require.NoError(t, err)
	assert.False(t, complete, "stopped at maxPages with more left")

	f = &fakeHistory{pages: []*OrderHistoryResponse{historyPage(1, "2026-10-01", "2026-09-30")}}
	_, complete, err = HistorySince(ctx, f, PurchaseOnline, since, 2, 2)
	require.NoError(t, err)
	assert.True(t, complete, "total_pages says that was all")
	assert.Equal(t, []int{1}, f.calls)
}

func TestPurchaseFromStore(t *testing.T) {
	var receipt StoreOrder
	loadJSON(t, "store_order.json", &receipt)
	p := PurchaseFromStore(&receipt)

	assert.Equal(t, "6032-2290-0172-8918", p.ID)
	assert.Equal(t, KindStore, p.Kind)
	assert.Equal(t, "2026-09-26T18:31:36-07:00", p.PlacedAt)
	assert.Equal(t, "1234", p.StoreID)
	assert.InDelta(t, 24.42, p.Total, 1e-9)
	assert.InDelta(t, 24.42, p.CardCharged, 1e-9)
	require.Len(t, p.Items, 4, "the $0 paper bag stays; it is on the receipt")
	assert.Equal(t, PurchaseItem{TCIN: "13202943", Name: "Whole Wheat Penne Pasta - 16oz", Quantity: 2, UnitPrice: 3.49, Price: 6.98, ProductType: "GROCERY"}, p.Items[0])
	assert.Equal(t, "Men's Crew Socks 6pk - Gray", p.Items[1].Name)
	assert.Equal(t, []Payment{{Type: "CREDIT_CARD", Amount: 24.42, Card: true}}, p.Payments)

	receipt.PaymentTransactions = []PaymentTransaction{
		{PaymentType: "GENERALLEDGERADJUSTMENT", PaymentSubType: "BAGDISCOUNT", SubTypeValue: "Reusable Bag Discount", Amount: 0.15},
		{PaymentType: "TARGETDEBIT", PaymentSubType: "NONE", SubTypeValue: "Target Circle Debit Card", Amount: 24.27},
	}
	assert.InDelta(t, 24.27, PurchaseFromStore(&receipt).CardCharged, 1e-9, "the bag discount isn't charged")

	receipt.PaymentTransactions = []PaymentTransaction{{PaymentType: "CREDIT_CARD"}}
	assert.InDelta(t, 24.42, PurchaseFromStore(&receipt).CardCharged, 1e-9, "a tender without an amount: the total")
}

func TestPurchaseFromOnlineWithCharges(t *testing.T) {
	var order OnlineOrder
	var first, second Invoice
	loadJSON(t, "split_order.json", &order)
	loadJSON(t, "split_invoice_2001.json", &first)
	loadJSON(t, "split_invoice_2002.json", &second)
	p := PurchaseFromOnline(&order, []*Invoice{&first, &second})

	assert.Equal(t, "912002800000001", p.ID)
	assert.Equal(t, KindOnline, p.Kind)
	assert.InDelta(t, 72.69, p.Total, 1e-9)
	require.Len(t, p.Charges, 2)
	c := p.Charges[0]
	assert.Equal(t, "2001", c.InvoiceID)
	assert.InDelta(t, 25.82, c.Total, 1e-9)
	assert.InDelta(t, 25.82, c.CardCharged, 1e-9)
	require.Len(t, c.Lines, 3)
	assert.Equal(t, ChargeLine{TCIN: "89120321", Name: "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464", Quantity: 1, Amount: 21.54, ProductType: "TOYS"}, c.Lines[0], "typed from the order's line")
	assert.True(t, c.Lines[2].Fee, "the PAPER_BAG line isn't on the order")
	assert.False(t, c.Lines[1].Fee)
	sum := 0.0
	for _, l := range append(p.Charges[0].Lines, p.Charges[1].Lines...) {
		sum += l.Amount
	}
	assert.InDelta(t, 25.82+46.87, sum, 0.005)

	// A coupon pays part of an invoice: it's in the total but not charged.
	first.Payments = []InvoicePayment{{Type: "MANUFACTURERCOUPON", SubType: "DIGITAL", TotalCharged: 1}, {Type: "VISA", SubType: "NONE", TotalCharged: 24.82}}
	assert.InDelta(t, 24.82, PurchaseFromOnline(&order, []*Invoice{&first}).Charges[0].CardCharged, 1e-9)

	// The order's payments can leave a tender out (seen: a second gift card only the invoice listed);
	// with its invoices read, the card charge is what they charged.
	first.Payments = []InvoicePayment{{Type: "TARGETGIFTCARD", SubType: "NONE", TotalCharged: 20}, {Type: "TARGETDEBIT", SubType: "NONE", TotalCharged: 5.82}}
	order.Payments = []PaymentTransaction{{PaymentType: "TARGETDEBIT", Amount: 52.69}}
	assert.InDelta(t, 5.82+46.87, PurchaseFromOnline(&order, []*Invoice{&first, &second}).CardCharged, 1e-9)
}

// Target lists an online order's payments net of later refunds: a bag fee refunded days after the
// charge left the card payment below what the bank had been charged. What the card was charged is
// the total less what gift cards paid (71 of 72 orders matched the bank this way).
func TestPurchaseFromOnlineCardCharged(t *testing.T) {
	var order OnlineOrder
	loadJSON(t, "online_order.json", &order)
	charged := func(payments ...PaymentTransaction) float64 {
		order.Payments = payments
		return PurchaseFromOnline(&order, nil).CardCharged
	}
	assert.InDelta(t, 35.67, charged(PaymentTransaction{PaymentType: "TARGETDEBIT", Amount: 35.17}), 1e-9, "a later refund doesn't lower the charge")
	assert.InDelta(t, 25.67, charged(PaymentTransaction{PaymentType: "TARGETDEBIT", Amount: 25.67}, PaymentTransaction{PaymentType: "TARGETGIFTCARD", Amount: 10}), 1e-9)
	assert.InDelta(t, 0, charged(PaymentTransaction{PaymentType: "TARGETGIFTCARD", Amount: 35.67}), 1e-9, "paid with a gift card: nothing charged")
	assert.InDelta(t, 35.67, charged(), 1e-9, "no payments listed: the total")

	var packages []Package
	require.NoError(t, json.Unmarshal([]byte(cancelledPackages), &packages))
	order.Packages = packages
	p := PurchaseFromOnline(&order, nil)
	require.Len(t, p.Items, 1, "cancelled items aren't items")
	assert.Equal(t, "Ceramic Coffee Mug", p.Items[0].Name)
}

func TestClientPurchase(t *testing.T) {
	var paths []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/post_orders/v1/912002800000001":
			serveFile(t, "split_order.json")(w, r)
		case "/post_order_invoices/v1/orders/912002800000001/invoices":
			serveFile(t, "split_invoices.json")(w, r)
		case "/post_order_invoices/v1/orders/912002800000001/invoices/2001":
			serveFile(t, "split_invoice_2001.json")(w, r)
		case "/post_order_invoices/v1/orders/912002800000001/invoices/2002":
			serveFile(t, "split_invoice_2002.json")(w, r)
		case "/guest_order_aggregations/v1/6032-2290-0172-8918/store_order_details":
			serveFile(t, "store_order.json")(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()

	online, err := client.Purchase(ctx, "912002800000001")
	require.NoError(t, err)
	assert.Len(t, online.Charges, 2, "the return invoice isn't read")
	assert.Equal(t, []string{
		"/post_orders/v1/912002800000001",
		"/post_order_invoices/v1/orders/912002800000001/invoices",
		"/post_order_invoices/v1/orders/912002800000001/invoices/2001",
		"/post_order_invoices/v1/orders/912002800000001/invoices/2002",
	}, paths)

	paths = nil
	receipt, err := client.Purchase(ctx, "6032-2290-0172-8918")
	require.NoError(t, err)
	assert.Equal(t, KindStore, receipt.Kind)
	assert.Len(t, paths, 1)

	_, err = client.Purchase(ctx, "912002800000404")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestClientSummaries(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("order_purchase_type") == PurchaseStore {
			serveFile(t, "history_store.json")(w, r)
			return
		}
		serveFile(t, "history_online.json")(w, r)
	})
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	summaries, complete, err := client.Summaries(context.Background(), ListOptions{Since: since})
	require.NoError(t, err)
	assert.True(t, complete)
	var ids []string
	for _, s := range summaries {
		ids = append(ids, s.ID+" "+s.Kind+" "+s.PlacedAt[:10])
		assert.False(t, ParseTime(s.PlacedAt).Before(since))
	}
	assert.Equal(t, []string{
		"6032-2290-0172-8918 store 2026-09-26",
		"6032-2290-0172-0001 store 2026-09-20", // 16:00 UTC
		"912002749053897 online 2026-09-20",    // 10:02 UTC
	}, ids, "newest first; the July receipt is before since")
	assert.Equal(t, "Return", summaries[1].OrderType)

	onlyOnline, _, err := client.Summaries(context.Background(), ListOptions{Since: since, Until: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Kinds: []string{KindOnline}})
	require.NoError(t, err)
	require.Len(t, onlyOnline, 1)
	assert.Equal(t, "912002749053897", onlyOnline[0].ID)
	assert.Equal(t, "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464", onlyOnline[0].Items[0].Name)

	_, _, err = client.Summaries(context.Background(), ListOptions{Since: since, Kinds: []string{"mail"}})
	assert.Error(t, err)
}

func TestClientPurchaseOf(t *testing.T) {
	var order OnlineOrder
	loadJSON(t, "online_order.json", &order)
	order.Packages[0].OrderLines[0].Item.Description = "" // sent without its catalog fields
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/post_orders/v1/orders/history":
			serveFile(t, "history_online.json")(w, r)
		case "/post_orders/v1/" + order.OrderNumber:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(order)
		default:
			http.NotFound(w, r) // no invoices: not charged yet
		}
	})
	ctx := context.Background()
	summaries, _, err := client.Summaries(ctx, ListOptions{Since: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), Kinds: []string{KindOnline}})
	require.NoError(t, err)
	require.Len(t, summaries, 1)

	p, err := client.PurchaseOf(ctx, summaries[0])
	require.NoError(t, err)
	assert.Equal(t, "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464", p.Items[0].Name, "named from the history entry")

	p, err = client.Purchase(ctx, summaries[0].ID)
	require.NoError(t, err)
	assert.Empty(t, p.Items[0].Name, "Purchase has no history entry")

	p, err = client.PurchaseOf(ctx, Summary{ID: order.OrderNumber})
	require.NoError(t, err)
	assert.Empty(t, p.Items[0].Name, "a Summary made by hand has no entry either")
}

type fakeReader struct {
	online   *OnlineOrder
	store    *StoreOrder
	list     *InvoiceList
	invoices map[string]*Invoice
	calls    []string
}

func (f *fakeReader) OnlineOrder(_ context.Context, n string) (*OnlineOrder, error) {
	f.calls = append(f.calls, "online "+n)
	return f.online, nil
}

func (f *fakeReader) StoreOrder(_ context.Context, id string) (*StoreOrder, error) {
	f.calls = append(f.calls, "store "+id)
	return f.store, nil
}

func (f *fakeReader) Invoices(_ context.Context, n string) (*InvoiceList, error) {
	f.calls = append(f.calls, "invoices "+n)
	if f.list == nil {
		return &InvoiceList{}, nil
	}
	return f.list, nil
}

func (f *fakeReader) Invoice(_ context.Context, n, id string) (*Invoice, error) {
	f.calls = append(f.calls, "invoice "+id)
	if inv := f.invoices[id]; inv != nil {
		return inv, nil
	}
	return nil, fmt.Errorf("%w: invoice %s", ErrNotFound, id)
}

// oneChargeReader serves split_order.json charged once: invoice 3000 has every line of the two
// split invoices, the PAPER_BAG line included, for $72.69 on the Target Circle Debit Card.
func oneChargeReader(t *testing.T) *fakeReader {
	var order OnlineOrder
	var first, second Invoice
	loadJSON(t, "split_order.json", &order)
	loadJSON(t, "split_invoice_2001.json", &first)
	loadJSON(t, "split_invoice_2002.json", &second)
	whole := first
	whole.ID, whole.TotalAmount = "3000", 72.69
	whole.Lines = append(append([]InvoiceLine{}, first.Lines...), second.Lines...)
	whole.Payments = []InvoicePayment{{Type: "TARGETDEBIT", SubType: "NONE", TotalCharged: 72.69}}
	return &fakeReader{
		online:   &order,
		list:     &InvoiceList{Invoices: []InvoiceSummary{{ID: "3000", Type: "SHIPMENT", Date: whole.Date, Amount: 72.69}}},
		invoices: map[string]*Invoice{"3000": &whole},
	}
}

func TestReadPurchaseSkipWholeInvoice(t *testing.T) {
	ctx := context.Background()
	skip := PurchaseOptions{SkipWholeInvoice: true}

	t.Run("charged once for its total: not read", func(t *testing.T) {
		r := oneChargeReader(t)
		p, err := ReadPurchase(ctx, r, "912002800000001", skip)
		require.NoError(t, err)
		assert.Equal(t, []string{"online 912002800000001", "invoices 912002800000001"}, r.calls)
		assert.Empty(t, p.Charges)
		assert.InDelta(t, 72.69, p.CardCharged, 1e-9)

		r.calls = nil
		p, err = ReadPurchase(ctx, r, "912002800000001", PurchaseOptions{})
		require.NoError(t, err)
		assert.Contains(t, r.calls, "invoice 3000", "read by default")
		assert.Len(t, p.Charges, 1)
	})

	// Bug (2026-11-13): a store pickup's grand total left out the 20-cent bag fee its one invoice
	// charged ($51.29 total, $51.49 charged and in the bank), so the order never matched.
	t.Run("a bag fee the total leaves out", func(t *testing.T) {
		r := oneChargeReader(t)
		r.online.Summary.GrandTotal = 72.49
		p, err := ReadPurchase(ctx, r, "912002800000001", skip)
		require.NoError(t, err)
		assert.Contains(t, r.calls, "invoice 3000")
		require.Len(t, p.Charges, 1)
		assert.InDelta(t, 72.49, p.Total, 1e-9)
		assert.InDelta(t, 72.69, p.CardCharged, 1e-9, "what the invoice charged, fee included")
	})

	t.Run("a coupon on the invoice", func(t *testing.T) {
		r := oneChargeReader(t)
		r.list.Invoices[0].Amount = 73.69
		inv := r.invoices["3000"]
		inv.TotalAmount = 73.69
		inv.Payments = []InvoicePayment{{Type: "MANUFACTURERCOUPON", SubType: "DIGITAL", TotalCharged: 1}, {Type: "TARGETDEBIT", SubType: "NONE", TotalCharged: 72.69}}
		p, err := ReadPurchase(ctx, r, "912002800000001", skip)
		require.NoError(t, err)
		require.Len(t, p.Charges, 1)
		assert.InDelta(t, 72.69, p.CardCharged, 1e-9)
	})

	t.Run("a first shipment charged alone", func(t *testing.T) {
		r := oneChargeReader(t)
		var first Invoice
		loadJSON(t, "split_invoice_2001.json", &first)
		r.list.Invoices[0] = InvoiceSummary{ID: "2001", Type: "SHIPMENT", Date: first.Date, Amount: first.TotalAmount}
		r.invoices["2001"] = &first
		p, err := ReadPurchase(ctx, r, "912002800000001", skip)
		require.NoError(t, err)
		require.Len(t, p.Charges, 1)
		assert.InDelta(t, 25.82, p.CardCharged, 1e-9)
	})
}

// Target sometimes sends a line without its catalog fields (name, product type) while the history
// entry still has them (seen 2026-10-11 on a receipt).
func TestReadPurchaseHistory(t *testing.T) {
	ctx := context.Background()

	t.Run("a receipt item named from the history entry", func(t *testing.T) {
		var receipt StoreOrder
		loadJSON(t, "store_order.json", &receipt)
		receipt.OrderLines[1].Item = Item{TCIN: "54191097", UnitPrice: 12}
		r := &fakeReader{store: &receipt}
		history := OrderSummary{StoreReceiptID: receipt.StoreReceiptID, OrderLines: []OrderLine{{Item: Item{TCIN: "54191097", Description: "Men&#39;s Crew Socks 6pk - Gray"}}}}

		p, err := ReadPurchase(ctx, r, receipt.StoreReceiptID, PurchaseOptions{History: &history})
		require.NoError(t, err)
		assert.Equal(t, "Men's Crew Socks 6pk - Gray", p.Items[1].Name)
		assert.InDelta(t, 12, p.Items[1].Price, 1e-9)

		p, err = ReadPurchase(ctx, r, receipt.StoreReceiptID, PurchaseOptions{})
		require.NoError(t, err)
		assert.Empty(t, p.Items[1].Name, "nothing to name it from")
	})

	t.Run("an invoice line named from the history entry", func(t *testing.T) {
		r := oneChargeReader(t)
		r.online.Packages[0].OrderLines[0].Item.Description = ""
		r.invoices["3000"].Lines[0].Item.Description = ""
		history := OrderSummary{OrderNumber: "912002800000001", Packages: []Package{{OrderLines: []OrderLine{{Item: Item{TCIN: "89120321", Description: "LEGO City F1 Williams Racing &#38; Haas F1 Race Cars 60464"}}}}}}
		p, err := ReadPurchase(ctx, r, "912002800000001", PurchaseOptions{History: &history})
		require.NoError(t, err)
		assert.Equal(t, "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464", p.Items[0].Name)
		assert.Equal(t, "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464", p.Charges[0].Lines[0].Name)
	})

	t.Run("an online order sent without lines or total", func(t *testing.T) {
		var order OnlineOrder
		var history OrderHistoryResponse
		loadJSON(t, "online_order.json", &order)
		loadJSON(t, "history_online.json", &history)
		entry := history.Orders[0]
		entry.OrderLines, entry.Packages = nil, order.Packages
		order.Packages, order.Summary = nil, Totals{}
		p, err := ReadPurchase(ctx, &fakeReader{online: &order}, order.OrderNumber, PurchaseOptions{History: &entry})
		require.NoError(t, err)
		assert.Len(t, p.Items, 2)
		assert.InDelta(t, 35.67, p.Total, 1e-9)
		assert.InDelta(t, 35.67, p.CardCharged, 1e-9)
	})
}

// Target can split one order line over several lines of an invoice (seen in 3 invoices, e.g. two
// units of an item with a coupon on one), and every part repeats the order line's quantity. Listed
// as they come, 2 pajama sets read as 4.
func TestChargeLinesSplitByTarget(t *testing.T) {
	var order OnlineOrder
	var second Invoice
	loadJSON(t, "split_order.json", &order)
	loadJSON(t, "split_invoice_2002.json", &second)
	pajamas := second.Lines[1]
	first, rest := pajamas, pajamas
	first.EffectiveAmount, rest.EffectiveAmount = 15.16, 17.17
	second.Lines = []InvoiceLine{second.Lines[0], first, rest}

	lines := PurchaseFromOnline(&order, []*Invoice{&second}).Charges[0].Lines
	require.Len(t, lines, 2, "one line per order line")
	assert.Equal(t, ChargeLine{TCIN: pajamas.Item.TCIN, Name: "Boys' Pajama Set - Blue 8", Quantity: 2, Amount: 32.33, ProductType: "APPAREL"}, lines[1])

	// Parts with quantities of their own add up.
	first.Quantity, rest.Quantity = 1, 1
	second.Lines = []InvoiceLine{second.Lines[0], first, rest}
	lines = PurchaseFromOnline(&order, []*Invoice{&second}).Charges[0].Lines
	require.Len(t, lines, 2)
	assert.InDelta(t, 2, lines[1].Quantity, 1e-9)
}
