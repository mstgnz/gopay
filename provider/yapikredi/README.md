# Yapı Kredi (Posnet) provider

Yapı Kredi virtual POS over the Posnet XML service, with 3D Secure. Provider name and log table:
`yapikredi`.

Bank documents: "POSNET XML Servisleri Entegrasyon Dokümanı" 2.1.1.4 and "POSNET 3D Secure
Entegrasyonu" 2.0.1.6, from yapikredipos.com.tr, "Sanal POS Entegrasyon Dokümanları".

## Tenant config

| Key          | Value                                                        |
| ------------ | ------------------------------------------------------------ |
| `merchantId` | MID, 10 digits                                               |
| `terminalId` | TID, 8 characters (test TIDs can contain letters)            |
| `posnetId`   | Posnet ID, up to 16 digits                                   |
| `encKey`     | ENCKEY for the 3D MAC; fixed in the test system, 15-35 chars live |

The bank accepts requests only from IPs it whitelisted for the MID/TID; anything else answers
`0148`. Test IPs are added by mail to posnet.support@yapikredi.com.tr, live IPs in the corporate
internet banking (Üye İşyeri - Posnet - Bilgilerim - IP İşlemleri).

## Flows

- **Non-3D sale** (`use3D: false`): one `sale` call. `paymentId` is a 24-char orderID.
- **3D sale** (`use3D: true`): `oosRequestData` encrypts the payment; the answer is an HTML form that
  posts the payer to the bank's 3D page. `paymentId` is a 20-char XID. The bank posts
  `MerchantPacket`, `BankPacket` and `Sign` to the GoPay callback, which calls
  `oosResolveMerchantData` and, only when mdStatus is 1, xid/amount/currency match and the bank MAC
  verifies, `oosTranData` to charge. The browser's own fields are never trusted.
- **Cancel** (`DELETE`): `reverse` of the sale, same day only. After the bank's day end (00:00-00:05)
  the bank answers `0211`; use refund.
- **Refund**: `return`, partial and repeated allowed up to the sale amount. Before the day end the
  bank answers `0411`; use cancel. GoPay never switches between the two on its own.
- **Duplicate guard**: GoPay records each cancel and refund before sending it. When the bank's answer to
  GoPay is lost, the next cancel or refund of that payment first reads the `agreement` rows: one that landed is answered as done
  and not sent again, one that did not is sent. Until that is certain (two minutes after an operation with no
  clear answer, or rows GoPay cannot read) the answer is 409. The refusals `0211`, `0218` and `0411` are clear, so
  the refund or cancel to use instead can follow at once. A retry after a success GoPay recorded but
  the consumer never received is a new refund. Before a refund GoPay stores the total the bank has returned so far, so a
  refund made earlier in the bank's own panel does not confuse the check. One made there while GoPay's refund has
  no known outcome does: the answer then stays 409 until the operation is closed by hand. So does a lost refund whose
  total before it could not be read.
- **Status**: the `agreement` service, by orderID (`TDS_` + XID for 3D). Cancel and refund read the
  sale's hostLogKey from it too, so they do not depend on GoPay's log rows.

Only TRY is enabled (sent as `TL`). Installments are sent as given (`00` for a single payment);
there is no installment or commission inquiry.

## Status

| Bank answer                                   | Status                              |
| --------------------------------------------- | ----------------------------------- |
| Sale row, txnStatus 1                         | successful                          |
| Sale_Reverse, txnStatus 0, no Sale row (the sale's own row after a cancel) | cancelled |
| Sale row + successful Sale_Reverse            | cancelled                           |
| Paid Sale row + Sale_Reverse with txnStatus 0 (failed reversal) | successful        |
| Sale row + successful Returns below the sale amount | successful, with `refundedAmount` |
| Sale row + successful Returns covering the whole sale amount | refunded |
| Sale row + more successful Return than Return_Reverse rows, or a Return whose amount cannot be read | refunded, without `refundedAmount` |
| Sale row, txnStatus 0                         | failed                              |
| A row with a state or txnStatus GoPay does not know, or none | pending, logged as a warning |
| No record (E219), 3D, callback page open      | pending                             |
| No record, 3D, callback logged failed         | failed                              |
| No record, 3D, no callback logged, expired    | failed (`3D_SESSION_EXPIRED`, or the start's own error) |
| No record, any other case                     | error: outcome unknown, query again |

A cancel or refund the bank declines answers `success: false`, `status: failed`, the bank's code in `errorCode` and
a `resultCode`: `USE_REFUND` for `0211`, `USE_CANCEL` for `0411`, else `DECLINED`. The payment itself does not change.

A sale or 3D finance call that got no answer, or an answer without a verdict (`approved` neither 0, 1 nor 2), and a
3D finance answer whose MAC does not verify, answer `pending` with
`VERIFICATION_UNAVAILABLE` and `resultCode: UNKNOWN`; the status query settles it once the bank has a record. A sale
without 3D that the bank never recorded keeps answering HTTP 500 there, and a person has to close it.

## Card data

The XML request carries the PAN and CVV and is never logged or returned. Log rows get only
non-card fields (`saleRequest`, `oosRequest`, `*Response` keys). The 3D form's `posnetData2` is the
bank-encrypted card; the log sanitizer blanks it. Bank messages pass through `safeBankText`: a schema
rejection (which echoes the rejected value) becomes a generic text, and PAN-length digit runs are masked.

## Seen in the bank's test system (2026-12-29 and 2026-12-30)

- Answers are iso-8859-9 and spell the status `txnStatus`. States seen: `Sale`, `Sale_Reverse`, `Return`.
- A cancel leaves one row: the sale's own, now `Sale_Reverse` with txnStatus `0` and the same hostLogKey.
- Each refund adds its own `Return` row with txnStatus `1`; the `Sale` row stays.
- A refused cancel (`0218`, refunded sale) changes no row. A declined non-3D sale leaves no record (`E219`).
- Same-day refunds are approved there, so `0411` was not seen.
- Test cards of the XML document, section 2.5: four were approved, five answered `0082`, one `0041`, one `0005`.
- A full 3D sale through the API: the bank posts back with the `?state=` query of `merchantReturnURL` intact, and
  both of its response MACs verify with the amount format GoPay sends.
- Status, cancel and partial refund of a 3D sale behave as for a non-3D one, under `TDS_` + XID.
- A 3D start with another provider's test card is accepted; the authentication then fails and nothing is charged.

## Not verified yet

- The states `Return_Reverse`, `Capture` and `Capture_Reverse`: the code reads the last two like `Sale` and
  `Sale_Reverse`, but no real answer has shown any of the three.
- That a cancel refused after the day end (`0211`) leaves the `Sale` row unchanged.
- How an agreement row writes a whole-lira amount: `1,01` and `0,5` were seen, so `1` is read as one lira.
- That a refund before the day end answers `0411` in production; the test system approves it.

`yapikredi_integration_test.go` (`-tags integration`) runs a sale with status and cancel, a sale with
two partial refunds, a sale with a whole-lira refund, and a 3D start against the test system, and checks what
the duplicate guard reads after each cancel and refund; it only works from a whitelisted IP.
