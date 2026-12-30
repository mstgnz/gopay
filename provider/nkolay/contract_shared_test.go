package nkolay

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mstgnz/gopay/provider/providertest"
)

func TestSharedContract(t *testing.T) {
	providertest.RunContract(t, "nkolay", func(t *testing.T, tenantID int) providertest.ContractBank {
		p, bank := newBankProvider(t)
		p.tenantID = tenantID
		// sale is the form GoPay sent for the newest payment.
		sale := func() map[string]string {
			requests := bank.Requests()
			for i := len(requests) - 1; i >= 0; i-- {
				if requests[i].Path == endpointPayment {
					return requests[i].Form(t)
				}
			}
			t.Fatal("no payment reached Nkolay")
			return nil
		}

		return providertest.ContractBank{
			Adapter: p,
			Start: func(use3D, approved bool) {
				rest := `"RESPONSE_CODE":5,"ERROR_MESSAGE":"declined"`
				switch {
				case approved && use3D:
					rest = `"RESPONSE_CODE":2,"BANK_REQUEST_MESSAGE":"<form></form>"`
				case approved:
					rest = `"RESPONSE_CODE":2,"RESPONSE_DATA":"approved"`
				}
				bank.On(http.MethodPost, endpointPayment, fmt.Sprintf(`{"REFERENCE_CODE":"IKSIRPF%d",%s}`, time.Now().UnixNano(), rest))
			},
			Return: func(s providertest.Sale, approved bool) (string, map[string]string) {
				code := "0"
				if approved {
					code = responseCodeOK
				}
				return sale()["successUrl"], signedCallback(p.secretKey, s.PaymentID, code)
			},
			Record: func(s providertest.Sale) {
				clientRef, status := sale()["clientRefCode"], listStatusSuccess
				switch s.State {
				case providertest.SaleOpen:
					status = listStatusNew
				case providertest.SaleDeclined:
					status = listStatusError
				}
				rows := []string{saleRow(s.PaymentID, clientRef, status, "28.07.2026 10:16:13", formatAmount(s.Amount))}
				if s.State == providertest.SaleCancelled {
					rows = []string{listRow(s.PaymentID, clientRef, "CANCEL", listStatusSuccess)} // the sale's row turns into the cancel
				}
				for i := range s.Refunds {
					rows = append(rows, listRow(fmt.Sprintf("%s-%d", s.PaymentID, i), clientRef, "REFUND", listStatusSuccess))
				}
				bank.On(http.MethodPost, endpointPaymentList, listAnswer(strings.Join(rows, ",")))
			},
			Operation: func(approved bool) {
				answer := `{"RESPONSE_CODE":"0","ERROR_CODE":"VPS-1001","ERROR_MESSAGE":"refused"}`
				if approved {
					answer = `{"RESPONSE_CODE":"2","REFERENCE_CODE":"OP"}`
				}
				bank.On(http.MethodPost, endpointCancelRefund, answer)
			},
			StartUnsure: func() {
				bank.On(http.MethodPost, endpointPayment, fmt.Sprintf(`{"REFERENCE_CODE":"IKSIRPF%d","RESPONSE_CODE":9}`, time.Now().UnixNano()))
			},
			RefuseInquiry: func() { bank.On(http.MethodPost, endpointPaymentList, hashErrorAnswer) },
		}
	})
}
