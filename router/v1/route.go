package v1

import (
	"github.com/go-chi/chi/v5"
	"github.com/go-playground/validator/v10"
	"github.com/mstgnz/gopay/handler"
	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/infra/postgres"
	"github.com/mstgnz/gopay/provider"

	// Import for side-effect registration
	_ "github.com/mstgnz/gopay/provider/akbank"
	_ "github.com/mstgnz/gopay/provider/iyzico"
	_ "github.com/mstgnz/gopay/provider/nkolay"
	_ "github.com/mstgnz/gopay/provider/ozanpay"
	_ "github.com/mstgnz/gopay/provider/papara"
	_ "github.com/mstgnz/gopay/provider/paycell"
	_ "github.com/mstgnz/gopay/provider/payten"
	_ "github.com/mstgnz/gopay/provider/paytr"
	_ "github.com/mstgnz/gopay/provider/payu"
	_ "github.com/mstgnz/gopay/provider/stripe"
	_ "github.com/mstgnz/gopay/provider/yapikredi"
	_ "github.com/mstgnz/gopay/provider/ziraat"
)

// Routes defines all v1 API routes
func Routes(r chi.Router, postgresLogger *postgres.Logger, paymentService *provider.PaymentService, providerConfig *config.ProviderConfig) {
	// Initialize handlers
	validator := validator.New()
	analyticsHandler := handler.NewAnalyticsHandler(postgresLogger)
	paymentHandler := handler.NewPaymentHandler(paymentService, validator)
	configHandler := handler.NewConfigHandler(providerConfig, paymentService, validator)

	// Card storage (saved cards) handler
	cardRepo := provider.NewSavedCardRepository(config.App().DB.DB)
	cardService := provider.NewCardService(provider.NewDBPaymentLogger(config.App().DB), cardRepo, providerConfig, provider.NewPaymentStore(config.App().DB.DB))
	cardHandler := handler.NewCardHandler(cardService, validator)

	// Hosted checkout and marketplace: optional capabilities, like card storage.
	capabilityLogger := provider.NewDBPaymentLogger(config.App().DB)
	checkoutHandler := handler.NewCheckoutHandler(provider.NewCheckoutService(capabilityLogger, provider.NewPaymentStore(config.App().DB.DB)), validator)
	marketplaceHandler := handler.NewMarketplaceHandler(provider.NewMarketplaceService(capabilityLogger), validator)

	// Initialize provider-specific logger for logs handler
	providerLogger := provider.NewProviderSpecificLogger(config.App().DB)
	logsHandler := handler.NewLogsHandler(providerLogger, postgresLogger)

	// Payment routes (JWT protected)
	r.Route("/payments", func(r chi.Router) {
		r.Post("/{provider}", paymentHandler.ProcessPayment)

		// Card storage (saved cards) routes. Static "cards" segment takes precedence over the
		// {paymentID} wildcard in chi, so these do not collide with status/cancel routes.
		r.Post("/{provider}/cards/otp/send", cardHandler.SendOTP)
		r.Post("/{provider}/cards/otp/validate", cardHandler.ValidateOTP)
		r.Post("/{provider}/cards/register", cardHandler.RegisterCard)
		r.Get("/{provider}/cards", cardHandler.ListCards)
		r.Delete("/{provider}/cards/{cardId}", cardHandler.DeleteCard)
		r.Post("/{provider}/cards/{cardId}/pay", cardHandler.PayWithCard)

		// Hosted checkout (static "checkout" segment, like "cards"). Amounts are decimal strings.
		r.Post("/{provider}/checkout", checkoutHandler.StartCheckout)
		r.Get("/{provider}/checkout/{token}", checkoutHandler.CheckoutResult)
		r.Post("/{provider}/checkout/cancel", checkoutHandler.CancelPayment)
		r.Post("/{provider}/checkout/refund", checkoutHandler.RefundItem)

		// Marketplace sub-merchants and item approval.
		r.Post("/{provider}/submerchants", marketplaceHandler.CreateSubMerchant)
		r.Put("/{provider}/submerchants/{key}", marketplaceHandler.UpdateSubMerchant)
		r.Get("/{provider}/submerchants/{externalId}", marketplaceHandler.SubMerchantDetail)
		r.Post("/{provider}/items/{paymentTransactionId}/approve", marketplaceHandler.ApproveItem)
		r.Post("/{provider}/items/{paymentTransactionId}/disapprove", marketplaceHandler.DisapproveItem)

		r.Get("/{provider}/{paymentID}", paymentHandler.GetPaymentStatus)
		r.Delete("/{provider}/{paymentID}", paymentHandler.CancelPayment)
		r.Post("/{provider}/refund", paymentHandler.RefundPayment)
		r.Post("/{provider}/installments", paymentHandler.GetInstallments)
		r.Post("/{provider}/commission", paymentHandler.GetCommission)
	})

	// Configuration routes (JWT protected)
	r.Route("/config", func(r chi.Router) {
		r.Post("/tenant", configHandler.PostTenantConfig)
		r.Get("/tenant", configHandler.GetTenantConfig)
		r.Delete("/tenant", configHandler.DeleteTenantConfig)
	})

	// Logs routes (JWT protected)
	r.Route("/logs", func(r chi.Router) {
		r.Get("/{provider}", logsHandler.ListLogs)                           // GET /v1/logs/{provider}?status=success&hours=24
		r.Get("/{provider}/payment/{paymentID}", logsHandler.GetPaymentLogs) // GET /v1/logs/{provider}/payment/{paymentID}
		r.Get("/{provider}/errors", logsHandler.GetErrorLogs)                // GET /v1/logs/{provider}/errors?hours=24
		r.Get("/{provider}/stats", logsHandler.GetLogStats)                  // GET /v1/logs/{provider}/stats?hours=24
	})

	// Analytics routes (JWT protected)
	r.Route("/analytics", func(r chi.Router) {
		r.Get("/dashboard", analyticsHandler.GetDashboardStats)       // GET /v1/analytics/dashboard?hours=24
		r.Get("/providers", analyticsHandler.GetProviderStats)        // GET /v1/analytics/providers
		r.Get("/activity", analyticsHandler.GetRecentActivity)        // GET /v1/analytics/activity?limit=10
		r.Get("/trends", analyticsHandler.GetPaymentTrends)           // GET /v1/analytics/trends?hours=24
		r.Get("/tenants", analyticsHandler.GetActiveTenants)          // GET /v1/analytics/tenants
		r.Get("/providers/list", analyticsHandler.GetActiveProviders) // GET /v1/analytics/providers/list
		r.Get("/search", analyticsHandler.SearchPaymentByID)          // GET /v1/analytics/search?tenant_id=1&provider_id=paycell&payment_id=pay_123
	})
}
