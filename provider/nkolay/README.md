# Nkolay Payment Integration Guide

## Overview

Nkolay is a Turkish payment gateway provider that offers secure payment processing solutions. This integration allows you to process payments through Nkolay's API using GoPay's unified interface.

[Nkolay API Documentation](https://paynkolay.com.tr/entegrasyon)

## Features

- **Non-3D Payments**: Direct payment processing without 3D Secure
- **3D Secure Payments**: Enhanced security with 3D authentication
- **Payment Status Inquiry**: Real-time payment status checking
- **Refund Operations**: Refund an amount of a sale on a later day
- **Payment Cancellation**: Cancel a whole sale on the day it was taken
- **Webhook Validation**: Secure webhook notification handling
- **Multi-currency Support**: Support for TRY and other currencies

## Configuration

### Environment Variables

Add these configuration variables to your `.env` file:

```bash
# Nkolay API credentials
NKOLAY_API_KEY=your_nkolay_api_key
NKOLAY_SECRET_KEY=your_nkolay_secret_key
NKOLAY_MERCHANT_ID=your_merchant_id
NKOLAY_ENVIRONMENT=sandbox  # or 'production'

# GoPay base URL for callbacks
APP_URL=https://your-gopay-domain.com
```

### Provider Configuration

```go
import (
    "github.com/mstgnz/gopay/provider"
    _ "github.com/mstgnz/gopay/provider/nkolay" // Import to register provider
)

// Create payment service
paymentService := provider.NewPaymentService()

// Add Nkolay provider
nkolayConfig := map[string]string{
    "apiKey":      "your-api-key",
    "secretKey":   "your-secret-key",
    "merchantId":  "your-merchant-id",
    "environment": "sandbox", // or "production"
}

err := paymentService.AddProvider("nkolay", nkolayConfig)
if err != nil {
    log.Fatal("Failed to add Nkolay provider:", err)
}
```

## API Endpoints

| Method   | Endpoint                          | Description        |
| -------- | --------------------------------- | ------------------ |
| `POST`   | `/v1/payments/nkolay`             | Process payment    |
| `GET`    | `/v1/payments/nkolay/{paymentID}` | Get payment status |
| `DELETE` | `/v1/payments/nkolay/{paymentID}` | Cancel payment     |
| `POST`   | `/v1/payments/nkolay/refund`      | Process refund     |
| `POST`   | `/v1/callback/nkolay`             | 3D Secure callback |
| `POST`   | `/v1/webhooks/nkolay`             | Webhook endpoint   |

## Usage Examples

### 1. Non-3D Payment

```bash
curl -X POST http://localhost:9999/v1/payments/nkolay \
  -H "Authorization: Bearer your_jwt_token" \
  -H "Content-Type: application/json" \
  -d '{
    "amount": 100.50,
    "currency": "TRY",
    "customer": {
      "name": "John",
      "surname": "Doe",
      "email": "john@example.com",
      "phoneNumber": "+905551234567"
    },
    "cardInfo": {
      "cardHolderName": "John Doe",
      "cardNumber": "5528790000000008",
      "expireMonth": "12",
      "expireYear": "2030",
      "cvv": "123"
    }
  }'
```

### 2. 3D Secure Payment

```bash
curl -X POST http://localhost:9999/v1/payments/nkolay \
  -H "Authorization: Bearer your_jwt_token" \
  -H "Content-Type: application/json" \
  -d '{
    "amount": 100.50,
    "currency": "TRY",
    "use3D": true,
    "callbackUrl": "https://yourapp.com/payment-callback",
    "customer": {
      "name": "John",
      "surname": "Doe",
      "email": "john@example.com",
      "phoneNumber": "+905551234567",
      "ipAddress": "192.168.1.1"
    },
    "cardInfo": {
      "cardHolderName": "John Doe",
      "cardNumber": "5528790000000008",
      "expireMonth": "12",
      "expireYear": "2030",
      "cvv": "123"
    }
  }'
```

### 3. Payment Status Inquiry

```bash
curl -X GET "http://localhost:9999/v1/payments/nkolay/{paymentID}?environment=production" \
  -H "Authorization: Bearer your_jwt_token"
```

`paymentID` is the Nkolay `REFERENCE_CODE` GoPay returned when the payment started (or GoPay's own
`gopay_...` clientRefCode). The status comes from Nkolay's PaymentList ("İşlem Doğrulama Servisi"):

| PaymentList | GoPay `status` |
| --- | --- |
| sale `SUCCESS` | `successful`; `cancelled` when a successful CANCEL row follows |
| sale `SUCCESS` with refunds GoPay made | `successful` with `refundedAmount`; `refunded` once they cover the whole sale |
| sale `SUCCESS` with a successful REFUND row, but no refund on GoPay's record | `refunded` |
| the sale's own row turned into `CANCEL` `SUCCESS` (how a cancel is listed) | `cancelled` |
| sale `ERROR` | `failed` |
| sale `NEW`, started 45 min ago or less | `pending` |
| sale `NEW`, started more than 45 min ago | `failed`, `resultCode: SESSION_EXPIRED` |
| no record (`CORE0305`) for a `gopay_...` id whose 3D start Nkolay rejected | `failed`, with the start's `errorCode` and message |
| any other no record (a failed `CANCEL` row alone included), or Nkolay error | HTTP 500, never a guessed status |

`amount` is the sale row's `TRANSACTION_AMOUNT`, the amount GoPay sent, for any installment count.
`AUTHORIZATION_AMOUNT`, what the card paid with Nkolay's commission, is not reported; the payment start answers the
amount GoPay sent too. When no sale row is listed (a cancelled sale) or its amount cannot be read, `amount` comes from
GoPay's own record of the payment, and is left out only when there is none. `currency` is always `TRY`.

A `gopay_...` id means Nkolay returned no `REFERENCE_CODE`. For a 3D start it refused the start, so no bank
page was shown and nothing can be charged; without 3D the outcome is open. The `failed` answer needs both Nkolay's refusal (logged on the
`/payment/3d` row) and PaymentList's `CORE0305`; a sale row in PaymentList always wins.

### 4. Refund Payment

```bash
curl -X POST http://localhost:9999/v1/payments/nkolay/refund \
  -H "Authorization: Bearer your_jwt_token" \
  -H "Content-Type: application/json" \
  -d '{
    "paymentId": "IKSIRPF0000001",
    "refundAmount": 50.25,
    "reason": "Customer request",
    "currency": "TRY"
  }'
```

### 5. Cancel Payment

```bash
curl -X DELETE http://localhost:9999/v1/payments/nkolay/{paymentID} \
  -H "Authorization: Bearer your_jwt_token" \
  -H "Content-Type: application/json" \
  -d '{
    "reason": "Customer cancellation"
  }'
```

### How cancel and refund work

Both call Nkolay's `CancelRefundPayment` with the cancel `sx` (`sxCancel`), per
paynkolay.com.tr/entegrasyon/09-cancel-refund-payment.php. `paymentId` is the Nkolay `REFERENCE_CODE`.

- Nkolay cancels only on the day of the sale and refunds only on a later day. GoPay does not check the
  day or the amount; Nkolay answers.
- Before sending, GoPay reads the sale from PaymentList. It must be a `SALES` row with this
  `REFERENCE_CODE` and `STATUS` `SUCCESS`. Its `TRX_DATE` gives `trxDate`, and for a cancel its
  `TRANSACTION_AMOUNT` gives `amount`. A refund sends `refundAmount`, rounded to the kuruş.
- A `gopay_...` id is refused: GoPay holds no Nkolay reference code for it. Every such id seen so far was
  a 3D start Nkolay rejected.

| Outcome | GoPay answer |
| --- | --- |
| Nkolay `responseCode` 2 | HTTP 200, `success: true`, `status` `cancelled` / `refunded` |
| another `responseCode` | HTTP 200, `success: false`, `status: failed`, `errorCode` from Nkolay's `ERROR_CODE` (else the code), `resultCode: DECLINED` |
| cancel of a sale PaymentList shows as cancelled | HTTP 200, `success: true`, `status: cancelled`: nothing is sent again |
| answer without a response code, unreadable, HTTP error, timeout | HTTP 500, error `failed to cancel payment` / `failed to refund payment`: the outcome is unknown |
| no connection to Nkolay | HTTP 503: nothing was sent |
| no successful sale in PaymentList, refund of a cancelled sale, PaymentList error, `gopay_...` id | HTTP 503, error `cancel not sent` / `refund not sent`: no cancel or refund reached Nkolay |

The request (with `sx` redacted) and Nkolay's answer are written to the operation's log row under
`providerCancelRefundRequest` and `providerCancelRefundResponse`.

After an unknown outcome GoPay answers 409 to every further cancel and refund of that payment, until an operator
checks Nkolay's panel and closes the operation. An answered `responseCode` other than 2 does not lock the payment.

Seen on the sandbox (2026-12-30): a partial refund gave no answer within 45 seconds, yet PaymentList listed it as its
own row, `REFUNDP` with status `NEW`, beside the unchanged `SALES` `SUCCESS` row. GoPay ignores `REFUNDP` rows, so the
status stays `successful`. Not yet seen: a refund row with status `SUCCESS`, and how a full refund is listed.

## Response Format

### Successful Payment Response

```json
{
  "success": true,
  "status": "successful",
  "paymentId": "nkolay_payment_123",
  "transactionId": "txn_456789",
  "amount": 100.5,
  "currency": "TRY",
  "message": "Payment successful",
  "systemTime": "2024-01-15T10:30:00Z"
}
```

### 3D Secure Payment Response

```json
{
  "success": true,
  "status": "pending",
  "paymentId": "nkolay_payment_123",
  "redirectUrl": "https://3dsecure.nkolay.com/auth?token=abc123",
  "html": "<form action='...' method='post'>...</form>",
  "amount": 100.5,
  "currency": "TRY",
  "message": "3D authentication required"
}
```

### Error Response

```json
{
  "success": false,
  "status": "failed",
  "errorCode": "INVALID_CARD",
  "resultCode": "DECLINED",
  "message": "Invalid card number",
  "amount": 100.5,
  "currency": "TRY"
}
```

A payment without 3D whose answer GoPay cannot read, or whose `RESPONSE_CODE` it does not know, answers `pending` with
`resultCode: UNKNOWN`: the card may have been charged. A 3D start answered so stays `failed`, no bank page was shown.
When Nkolay has no record of such a sale, its status query keeps answering HTTP 500 and a person has to close it.

## Error Codes

| Error Code               | Description                       |
| ------------------------ | --------------------------------- |
| `INSUFFICIENT_FUNDS`     | Insufficient funds in card        |
| `INVALID_CARD`           | Invalid card number or details    |
| `EXPIRED_CARD`           | Card has expired                  |
| `FRAUDULENT_TRANSACTION` | Transaction flagged as fraudulent |
| `CARD_DECLINED`          | Card declined by issuer           |
| `SYSTEM_ERROR`           | Nkolay system error               |

## Test Cards

For sandbox environment, you can use these test cards:

| Card Number      | Type       | 3D Secure | Expected Result    |
| ---------------- | ---------- | --------- | ------------------ |
| 5528790000000008 | MasterCard | Yes       | Success            |
| 4508034508034509 | Visa       | Yes       | Success            |
| 4157920000000002 | Visa       | No        | Success            |
| 5528790000000016 | MasterCard | Yes       | Insufficient Funds |
| 4508034508034517 | Visa       | Yes       | Invalid Card       |

**Common Test Card Details:**

- Expiry: Any future date (e.g., 12/2030)
- CVV: Any 3-digit number (e.g., 123)
- Cardholder Name: Any name

## Webhook Configuration

Nkolay will send webhook notifications to your configured endpoint. Configure the webhook URL in your Nkolay merchant panel:

```
https://your-gopay-domain.com/v1/webhooks/nkolay
```

### Webhook Payload Example

```json
{
  "paymentId": "nkolay_payment_123",
  "transactionId": "txn_456789",
  "status": "SUCCESS",
  "amount": 100.5,
  "currency": "TRY",
  "timestamp": 1642248600,
  "signature": "webhook_signature_hash"
}
```

## Security

### Request hashes

- Payment requests carry Nkolay's SHA-1 `hashData`.
- PaymentList requests carry `hashDatav2`: Base64(SHA-512(`sx|startDate|endDate|clientRefCode|secretKey`)).
- Cancel and refund requests carry `hashDatav2`: Base64(SHA-512(`sx|referenceCode|type|amount|trxDate|secretKey`)).

### 3D callback verification

- The 3D result is taken from the `hashDataV2` Nkolay posts with it (SHA-512 over `MERCHANT_NO`,
  `REFERENCE_CODE`, `AUTH_CODE`, `RESPONSE_CODE`, `USE_3D`, `RND`, `INSTALLMENT`,
  `AUTHORIZATION_AMOUNT`, `CURRENCY_CODE` and the secret key), and its `REFERENCE_CODE` must be the
  payment the callback URL was issued for. The `status` query parameter on the callback URL is not trusted.
- A callback that is not signed for its payment is settled through PaymentList; if that cannot
  answer, the result is `pending` with `errorCode: VERIFICATION_UNAVAILABLE` and `resultCode: UNKNOWN`, never
  `successful`.

## Integration Testing

Run integration tests with your Nkolay credentials:

```bash
# Set test credentials
export NKOLAY_API_KEY="test_api_key"
export NKOLAY_SECRET_KEY="test_secret_key"
export NKOLAY_MERCHANT_ID="test_merchant"
export NKOLAY_ENVIRONMENT="sandbox"

# Run Nkolay integration tests
make test-nkolay
```

## Production Checklist

Before going live with Nkolay:

- [ ] Obtain production API credentials from Nkolay
- [ ] Set `NKOLAY_ENVIRONMENT=production`
- [ ] Configure production webhook URLs
- [ ] Test with small amounts first
- [ ] Implement proper error handling
- [ ] Set up monitoring and logging
- [ ] Verify 3D Secure flow works correctly

## Support

For Nkolay-specific issues:

- Nkolay Documentation: [Nkolay Developer Portal](https://developer.nkolay.com)
- Nkolay Support: support@nkolay.com

For GoPay integration issues:

- GoPay Documentation: [GoPay GitHub](https://github.com/mstgnz/gopay)
- Create an issue on GitHub for bugs or feature requests

## API Version

This implementation is compatible with:

- **Nkolay API Version**: v1
- **GoPay Version**: v1.0+
- **Go Version**: 1.21+
