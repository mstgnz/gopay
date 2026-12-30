package yapikredi

import (
	"strconv"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func TestSharedContract(t *testing.T) {
	providertest.RunContract(t, providerName, func(t *testing.T, tenantID int) providertest.ContractBank {
		h := newHarness(t)
		p := NewProvider().(*YapiKrediProvider) // the real log rows and callback states
		if err := p.Initialize(map[string]string{
			"merchantId": testMID, "terminalId": testTID, "posnetId": testPosnetID, "encKey": testEncKey,
			"environment": "sandbox", provider.TenantIDConfigKey: strconv.Itoa(tenantID),
		}); err != nil {
			t.Fatal(err)
		}
		p.xmlURL, p.httpClient = h.p.xmlURL, h.p.httpClient

		var sale, operation string
		var threeD bank3D
		agreement := noRecord
		h.bank.reply = func(req posnetRequest) (int, string) {
			switch {
			case req.Sale != nil:
				return xmlReply(sale)
			case req.OOSRequestData != nil:
				return xmlReply(`<approved>1</approved><oosRequestDataResponse><data1>D</data1><data2>C</data2><sign>S</sign></oosRequestDataResponse>`)
			case req.OOSResolve != nil, req.OOSTran != nil:
				return threeD.reply(req)
			case req.Agreement != nil:
				return agreement(req)
			default:
				return xmlReply(operation)
			}
		}
		verdict := func(approved bool, refusal string) string {
			if approved {
				return `<approved>1</approved><hostlogkey>KEY</hostlogkey>`
			}
			return `<approved>0</approved><respCode>` + refusal + `</respCode><respText>refused</respText>`
		}
		lira := func(amount float64) string {
			return strings.Replace(strconv.FormatFloat(amount, 'f', -1, 64), ".", ",", 1)
		}

		return providertest.ContractBank{
			Adapter: p,
			Start:   func(_, approved bool) { sale = verdict(approved, "0005") },
			Return: func(s providertest.Sale, approved bool) (string, map[string]string) {
				amount, err := kurus(s.Amount)
				if err != nil {
					t.Fatal(err)
				}
				threeD = bank3D{xid: s.PaymentID, amount: amount, resolveApproved: "1", mdStatus: "0", tranApproved: "1"}
				if approved {
					threeD.mdStatus = mdStatusOK
				}
				return s.Page, callbackForm()
			},
			Record: func(s providertest.Sale) {
				rows := []string{amountRow("Sale", txnStatusOK, lira(s.Amount))}
				switch s.State {
				case providertest.SaleCancelled:
					rows[0] = amountRow("Sale_Reverse", txnStatusFailed, lira(s.Amount)) // the sale's row turns into the cancel
				case providertest.SaleDeclined:
					rows[0] = amountRow("Sale", txnStatusFailed, lira(s.Amount))
				}
				for _, refund := range s.Refunds {
					rows = append(rows, amountRow("Return", txnStatusOK, lira(refund)))
				}
				agreement = agreementReply(rows...)
				// A 3D payment reaches the bank's record only when it was financed.
				if len(s.PaymentID) == xidLength && s.State <= providertest.SaleDeclined {
					agreement = noRecord
				}
			},
			Operation:   func(approved bool) { operation = verdict(approved, "0218") },
			StartUnsure: func() { sale = `<respText>no verdict</respText>` },
			RefuseInquiry: func() {
				agreement = func(posnetRequest) (int, string) { return xmlReply(verdict(false, "0148")) }
			},
		}
	})
}
