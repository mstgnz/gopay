package yapikredi

import (
	"context"
	"testing"

	"github.com/mstgnz/gopay/provider"
)

const contractPaymentID = "GP2611241230450ABCDE"

func TestStatusCarriesTheMoney(t *testing.T) {
	sale := amountRow("Sale", "1", "1,01")
	for name, tc := range map[string]struct {
		rows             []string
		amount, refunded float64
	}{
		"paid":                         {rows: []string{sale}, amount: 1.01},
		"whole lira":                   {rows: []string{amountRow("Sale", "1", "1500")}, amount: 1500},
		"declined":                     {rows: []string{amountRow("Sale", "0", "1,01")}, amount: 1.01},
		"partly refunded":              {rows: []string{amountRow("Return", "1", "0,5"), sale, amountRow("Return", "1", "0,25")}, amount: 1.01, refunded: 0.75},
		"refused refund":               {rows: []string{sale, amountRow("Return", "0", "0,5")}, amount: 1.01},
		"cancelled, sale row turned":   {rows: []string{amountRow("Sale_Reverse", "0", "1,01")}, amount: 1.01},
		"cancelled, own row":           {rows: []string{sale, amountRow("Sale_Reverse", "1", "1,01")}, amount: 1.01},
		"refund reversed":              {rows: []string{sale, amountRow("Return", "1", "0,5"), amountRow("Return_Reverse", "1", "0,5")}, amount: 1.01},
		"refund of an unreadable size": {rows: []string{sale, amountRow("Return", "1", "0.5")}, amount: 1.01},
		"sale of an unreadable size":   {rows: []string{amountRow("Sale", "1", "1.01")}},
		"unknown row":                  {rows: []string{sale, amountRow("Mystery", "1", "0,5"), amountRow("Return", "1", "0,5")}, amount: 1.01},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.bank.reply = agreementReply(tc.rows...)
			resp, err := h.p.GetPaymentStatus(context.Background(), provider.GetPaymentStatusRequest{PaymentID: contractPaymentID})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Currency != "TRY" || resp.Amount != tc.amount || resp.RefundedAmount != tc.refunded {
				t.Errorf("%v %q refunded %v, want %v TRY %v", resp.Amount, resp.Currency, resp.RefundedAmount, tc.amount, tc.refunded)
			}
		})
	}
}

func TestExpiredSessionResultCode(t *testing.T) {
	h := newHarness(t)
	h.bank.reply, h.phase = noRecord, provider.CallbackClosed
	resp, err := h.p.GetPaymentStatus(context.Background(), provider.GetPaymentStatusRequest{PaymentID: contractPaymentID})
	if err != nil || resp.ResultCode != provider.ResultSessionExpired || resp.Currency != "TRY" {
		t.Errorf("expired: %+v, %v", resp, err)
	}
}

func TestOperationResultCodes(t *testing.T) {
	paid := []string{row("Sale", "1", "SALEKEY")}
	for code, want := range map[string]provider.ResultCode{
		"0211": provider.ResultUseRefund, "0411": provider.ResultUseCancel, "0218": "", "0999": "",
	} {
		h := newHarness(t)
		h.bank.reply = operationBank(paid, 200, `<approved>0</approved><respCode>`+code+`</respCode>`)
		cancel, err := h.p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: contractPaymentID})
		if err != nil || cancel.ResultCode != want {
			t.Errorf("cancel %s: %+v, %v; want %q", code, cancel, err, want)
		}
		refund, err := h.p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: contractPaymentID, RefundAmount: 1})
		if err != nil || refund.ResultCode != want {
			t.Errorf("refund %s: %+v, %v; want %q", code, refund, err, want)
		}
	}
}

func TestSaleResultCodes(t *testing.T) {
	h := newHarness(t)
	h.bank.reply = func(posnetRequest) (int, string) { return 503, "unavailable" }
	if resp, err := h.p.CreatePayment(context.Background(), paymentRequest()); err != nil || resp.ResultCode != provider.ResultUnknown {
		t.Errorf("lost sale: %+v, %v", resp, err)
	}
	h.bank.reply = func(posnetRequest) (int, string) {
		return xmlReply(`<approved>2</approved><respCode>0127</respCode>`)
	}
	if resp, err := h.p.CreatePayment(context.Background(), paymentRequest()); err != nil || resp.ResultCode != provider.ResultUnknown {
		t.Errorf("order reported as used: %+v, %v", resp, err)
	}
	h.bank.reply = func(posnetRequest) (int, string) {
		return xmlReply(`<approved>0</approved><respCode>0051</respCode>`)
	}
	if resp, err := h.p.CreatePayment(context.Background(), paymentRequest()); err != nil || resp.ResultCode != provider.ResultInsufficientFunds {
		t.Errorf("no limit: %+v, %v", resp, err)
	}
	h.bank.reply = func(posnetRequest) (int, string) { return xmlReply(`<respText>no verdict</respText>`) }
	if resp, err := h.p.CreatePayment(context.Background(), paymentRequest()); err != nil || resp.Status != provider.StatusPending || resp.ResultCode != provider.ResultUnknown || resp.PaymentID == "" {
		t.Errorf("sale without a verdict: %+v, %v", resp, err)
	}
	good := bank3D{xid: contractPaymentID, amount: "12345", resolveApproved: "1", mdStatus: "1", tranApproved: "1"}
	lost, forged, mute := good, good, good
	lost.tranDie, forged.breakTranMAC, mute.tranApproved = true, true, ""
	for name, bank := range map[string]bank3D{"lost finance": lost, "forged finance": forged, "finance without a verdict": mute} {
		h.bank.reply = bank.reply
		if resp, err := h.p.Complete3DPayment(context.Background(), callbackState(), callbackForm()); err != nil || resp.Status != provider.StatusPending || resp.ResultCode != provider.ResultUnknown {
			t.Errorf("%s: %+v, %v", name, resp, err)
		}
	}
}
