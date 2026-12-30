package paycell

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func TestSharedContract(t *testing.T) {
	providertest.RunContract(t, "paycell", func(t *testing.T, tenantID int) providertest.ContractBank {
		p, bank := newBankProvider(t, nil)
		p.tenantID, p.logWriter = tenantID, nil // the real log rows
		encode := func(v any) string {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		answer := func(id, code string) string {
			return encode(map[string]any{"responseHeader": PaycellResponseHeader{TransactionID: id, ResponseCode: code, ResponseDescription: "answer " + code}})
		}
		kurus := func(amount float64) string { return strconv.FormatInt(provider.MinorUnits(amount), 10) }

		var recorded providertest.Sale
		return providertest.ContractBank{
			Adapter: p,
			Start: func(_, approved bool) {
				id, code := fmt.Sprintf("PC-%d", time.Now().UnixNano()), "1"
				if approved {
					code = responseCodeSuccess
				}
				bank.On(http.MethodPost, endpointGetCardTokenSecure, `{"header":{"responseCode":"0"},"cardToken":"CARD-TOKEN"}`)
				bank.On(http.MethodPost, endpointProvisionAll, answer(id, code))
				bank.On(http.MethodPost, endpointGetThreeDSession, encode(PaycellGetThreeDSessionResponse{
					ThreeDSessionId: "3D-" + id, ResponseHeader: PaycellResponseHeader{TransactionID: id, ResponseCode: code, ResponseDescription: "session"},
				}))
			},
			Return: func(sale providertest.Sale, approved bool) (string, map[string]string) {
				result := PaycellThreeDOperationResult{ThreeDResult: "10009", ThreeDResultDescription: "wrong password"}
				if approved {
					result = PaycellThreeDOperationResult{ThreeDResult: responseCodeSuccess, ThreeDResultDescription: "ok"}
				}
				bank.On(http.MethodPost, endpointGetThreeDSessionResult, encode(PaycellGetThreeDSessionResultResponse{ThreeDOperationResult: result}))
				return sale.Page, map[string]string{}
			},
			Record: func(sale providertest.Sale) {
				recorded = sale
				rows := []PaycellProvisionListItem{provision("SALE", responseCodeSuccess, kurus(sale.Amount))}
				switch sale.State {
				case providertest.SaleDeclined:
					rows[0].ResponseCode = "1"
				case providertest.SaleCancelled:
					rows = append(rows, provision("REVERSE", responseCodeSuccess, kurus(sale.Amount)))
				}
				for _, refund := range sale.Refunds {
					rows = append(rows, provision("REFUND", responseCodeSuccess, kurus(refund)))
				}
				for i := range rows {
					rows[i].ResponseDescription = "row"
				}
				bank.On(http.MethodPost, endpointInquireAll, encode(PaycellInquireResponse{
					ProvisionList: rows, ResponseHeader: PaycellResponseHeader{ResponseCode: responseCodeSuccess},
				}))
			},
			Operation: func(approved bool) {
				code := "1"
				if approved {
					code = responseCodeSuccess
				}
				if approved && recorded.State == providertest.SaleCancelled {
					code = responseCodeAlreadyReversed
				}
				bank.On(http.MethodPost, endpointReverse, answer("OP", code))
				bank.On(http.MethodPost, endpointRefundAll, answer("OP", code))
			},
			StartUnsure: func() {
				bank.On(http.MethodPost, endpointGetCardTokenSecure, `{"header":{"responseCode":"0"},"cardToken":"CARD-TOKEN"}`)
				bank.On(http.MethodPost, endpointProvisionAll, answer(fmt.Sprintf("PC-%d", time.Now().UnixNano()), "3017"))
			},
			RefuseInquiry: func() { bank.On(http.MethodPost, endpointInquireAll, answer("INQ", "1")) },
		}
	})
}
