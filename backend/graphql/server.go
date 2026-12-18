package graphql

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Gpay-Remit/gpay-remit/config"
	"github.com/Gpay-Remit/gpay-remit/middleware"
	"github.com/Gpay-Remit/gpay-remit/models"
	"github.com/Gpay-Remit/gpay-remit/services"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

type Server struct {
	db          *gorm.DB
	cfg         *config.Config
	subMu       sync.RWMutex
	subscribers map[*websocket.Conn]chan []byte
}

const (
	maxQueryDepth      = 10
	maxQueryComplexity = 1000
)

// validateQueryCost applies structural limits before query execution. It
// ignores comments and string literals so braces inside user values do not
// affect the depth calculation.
func validateQueryCost(query string) error {
	depth, maxDepth, complexity := 0, 0, 0
	inString, blockString, escaped, inComment := false, false, false, false
	parenDepth := 0
	for i := 0; i < len(query); {
		ch := query[i]
		if inComment {
			if ch == '\n' || ch == '\r' {
				inComment = false
			}
			i++
			continue
		}
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			i++
			continue
		}
		if blockString {
			if i+2 < len(query) && query[i:i+3] == `"""` {
				blockString = false
				i += 3
				continue
			}
			i++
			continue
		}
		if ch == '#' {
			inComment = true
			i++
			continue
		}
		if ch == '"' {
			if i+2 < len(query) && query[i:i+3] == `"""` {
				blockString = true
				i += 3
				continue
			}
			inString = true
			i++
			continue
		}
		switch ch {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '{':
			depth++
			if depth > maxDepth {
				maxDepth = depth
			}
		case '}':
			depth--
			if depth < 0 {
				return fmt.Errorf("invalid GraphQL query: unexpected closing brace")
			}
		default:
			if depth > 0 && parenDepth == 0 && isGraphQLNameStart(ch) {
				start := i
				for i < len(query) && isGraphQLNameContinue(query[i]) {
					i++
				}
				name := query[start:i]
				if !isGraphQLKeyword(name) {
					complexity++
				}
				continue
			}
		}
		i++
	}
	if inString || blockString || depth != 0 || parenDepth != 0 {
		return fmt.Errorf("invalid GraphQL query: unclosed string or selection")
	}
	if maxDepth > maxQueryDepth {
		return fmt.Errorf("query depth limit exceeded: maximum is %d", maxQueryDepth)
	}
	if complexity > maxQueryComplexity {
		return fmt.Errorf("query complexity limit exceeded: maximum is %d", maxQueryComplexity)
	}
	return nil
}

func isGraphQLNameStart(ch byte) bool {
	return ch == '_' || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z')
}
func isGraphQLNameContinue(ch byte) bool { return isGraphQLNameStart(ch) || (ch >= '0' && ch <= '9') }
func isGraphQLKeyword(name string) bool {
	switch name {
	case "query", "mutation", "subscription", "fragment", "on", "true", "false", "null":
		return true
	default:
		return false
	}
}

func NewServer(db *gorm.DB, cfg *config.Config) *Server {
	return &Server{
		db:          db,
		cfg:         cfg,
		subscribers: make(map[*websocket.Conn]chan []byte),
	}
}

var subscriptionUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
	Subprotocols: []string{"graphql-transport-ws"},
}

// SubscriptionHandler provides GraphQL-over-WebSocket subscriptions using the
// graphql-transport-ws protocol.
func (s *Server) SubscriptionHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		conn, err := subscriptionUpgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		messages := make(chan []byte, 16)
		s.subMu.Lock()
		s.subscribers[conn] = messages
		s.subMu.Unlock()
		defer func() {
			s.subMu.Lock()
			delete(s.subscribers, conn)
			s.subMu.Unlock()
		}()

		go func() {
			for message := range messages {
				_ = conn.WriteMessage(websocket.TextMessage, message)
			}
		}()

		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var envelope struct {
				ID      string                 `json:"id"`
				Type    string                 `json:"type"`
				Payload map[string]interface{} `json:"payload"`
			}
			if err := json.Unmarshal(payload, &envelope); err != nil {
				continue
			}
			switch envelope.Type {
			case "connection_init":
				s.writeSubscriptionMessage(conn, map[string]interface{}{"type": "connection_ack"})
			case "subscribe":
				s.writeSubscriptionMessage(conn, map[string]interface{}{
					"type": "next",
					"id":   envelope.ID,
					"payload": map[string]interface{}{
						"data": map[string]interface{}{
							"remittanceStatusChanged": RemittanceStatusChangedPayload{},
						},
					},
				})
				go s.streamRemittanceStatus(conn, envelope)
			case "complete":
				s.writeSubscriptionMessage(conn, map[string]interface{}{"type": "complete", "id": envelope.ID})
			case "ping":
				s.writeSubscriptionMessage(conn, map[string]interface{}{"type": "pong"})
			}
		}
	}
}

func (s *Server) writeSubscriptionMessage(conn *websocket.Conn, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.subMu.RLock()
	messages, ok := s.subscribers[conn]
	s.subMu.RUnlock()
	if ok {
		select {
		case messages <- data:
		default:
		}
	}
}

func (s *Server) streamRemittanceStatus(conn *websocket.Conn, envelope struct {
	ID      string                 `json:"id"`
	Type    string                 `json:"type"`
	Payload map[string]interface{} `json:"payload"`
}) {
	remittanceID := ""
	if variables, ok := envelope.Payload["variables"].(map[string]interface{}); ok {
		if value, ok := variables["remittanceId"].(string); ok {
			remittanceID = value
		}
	}

	lastStatus := ""
	lastTxHash := ""
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		var payment models.Payment
		query := s.db
		if remittanceID != "" {
			query = query.Where("id = ?", remittanceID).First(&payment)
		} else {
			query = query.Order("updated_at DESC").First(&payment)
		}
		if query.Error != nil {
			continue
		}
		if payment.Status == lastStatus && payment.TxHash == lastTxHash {
			continue
		}
		lastStatus = payment.Status
		lastTxHash = payment.TxHash
		s.writeSubscriptionMessage(conn, map[string]interface{}{
			"type": "next",
			"id":   envelope.ID,
			"payload": map[string]interface{}{
				"data": map[string]interface{}{
					"remittanceStatusChanged": RemittanceStatusChangedPayload{
						RemittanceID: fmt.Sprintf("%d", payment.ID),
						Status:       payment.Status,
						TxHash:       payment.TxHash,
						UpdatedAt:    payment.UpdatedAt.Format(time.RFC3339),
					},
				},
			},
		})
	}
}

func (s *Server) PlaygroundHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		html := `<!DOCTYPE html>
<html>
<head>
    <title>Gpay-Remit GraphQL Playground</title>
    <link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/graphql-playground-react/build/static/css/index.css" />
    <link rel="shortcut icon" href="https://cdn.jsdelivr.net/npm/graphql-playground-react/build/favicon.png" />
    <script src="https://cdn.jsdelivr.net/npm/graphql-playground-react/build/static/js/middleware.js"></script>
</head>
<body>
    <div id="root">
        <style>
            body { background-color: #172b4d; font-family: Open Sans, sans-serif; height: 100vh; margin: 0; overflow: hidden; }
            #root { height: 100%; }
        </style>
        <script>
            window.addEventListener('load', function (event) {
                GraphQLPlayground.init(document.getElementById('root'), {
                    endpoint: '/graphql'
                })
            })
        </script>
    </div>
</body>
</html>`
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, html)
	}
}

func (s *Server) QueryHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req RequestBody
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"errors": []gin.H{{"message": "Invalid JSON request: " + err.Error()}}})
			return
		}

		query := strings.TrimSpace(req.Query)
		if query == "" {
			c.JSON(http.StatusBadRequest, gin.H{"errors": []gin.H{{"message": "Query cannot be empty"}}})
			return
		}
		if err := validateQueryCost(query); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"errors": []gin.H{{"message": err.Error()}}})
			return
		}

		if strings.Contains(query, "mutation") {
			userIDValue, exists := c.Get("userID")
			if !exists {
				middleware.JwtAuthMiddleware(s.db, s.cfg)(c)
				if c.IsAborted() {
					return
				}
				userIDValue, exists = c.Get("userID")
			}
			if !exists {
				c.JSON(http.StatusUnauthorized, gin.H{"errors": []gin.H{{"message": "Authentication is required for mutations"}}})
				return
			}
			if _, ok := userIDValue.(uint); !ok {
				c.JSON(http.StatusUnauthorized, gin.H{"errors": []gin.H{{"message": "Invalid authenticated user"}}})
				return
			}
		}

		userIDVal, _ := c.Get("userID")
		var userID uint
		if u, ok := userIDVal.(uint); ok {
			userID = u
		}

		res, err := s.ExecuteQueryContext(c.Request.Context(), query, req.Variables, userID)
		if err != nil {
			c.JSON(http.StatusOK, gin.H{
				"data":   res,
				"errors": []gin.H{{"message": err.Error()}},
			})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"data": res,
		})
	}
}

func (s *Server) ExecuteQuery(query string, variables map[string]interface{}, currentUserID uint) (map[string]interface{}, error) {
	return s.ExecuteQueryContext(context.Background(), query, variables, currentUserID)
}

func (s *Server) ExecuteQueryContext(ctx context.Context, query string, variables map[string]interface{}, currentUserID uint) (map[string]interface{}, error) {
	if err := validateQueryCost(query); err != nil {
		return nil, err
	}
	db := s.db.WithContext(ctx)
	data := make(map[string]interface{})

	// Handle introspection query (__schema)
	if strings.Contains(query, "__schema") || strings.Contains(query, "__type") {
		data["__schema"] = gin.H{
			"types": []gin.H{
				{"name": "User", "kind": "OBJECT"},
				{"name": "Contact", "kind": "OBJECT"},
				{"name": "Payment", "kind": "OBJECT"},
				{"name": "CreateRemittanceInput", "kind": "INPUT_OBJECT"},
				{"name": "ExchangeRate", "kind": "OBJECT"},
				{"name": "Query", "kind": "OBJECT"},
				{"name": "Mutation", "kind": "OBJECT"},
				{"name": "Subscription", "kind": "OBJECT"},
			},
		}
		return data, nil
	}

	// 1. Query: me
	if strings.Contains(query, "me") {
		if currentUserID == 0 {
			data["me"] = nil
		} else {
			var user models.User
			if err := db.First(&user, currentUserID).Error; err == nil {
				data["me"] = UserGQL{
					ID:             fmt.Sprintf("%d", user.ID),
					Email:          user.Email,
					Name:           user.Name,
					StellarAddress: user.StellarAddress,
					Role:           user.Role,
					Country:        user.Country,
					IsActive:       user.IsActive,
				}
			} else {
				data["me"] = nil
			}
		}
	}

	// 2. Query: contacts
	if strings.Contains(query, "contacts") {
		var contacts []models.Contact
		db.Where("user_id = ?", currentUserID).Order("created_at DESC").Find(&contacts)
		resList := make([]ContactGQL, 0, len(contacts))
		for _, ct := range contacts {
			resList = append(resList, ContactGQL{
				ID:                 fmt.Sprintf("%d", ct.ID),
				UserID:             fmt.Sprintf("%d", ct.UserID),
				Nickname:           ct.Nickname,
				StellarAddress:     ct.StellarAddress,
				Currency:           ct.Currency,
				Email:              ct.Email,
				Notes:              ct.Notes,
				VerificationStatus: string(ct.VerificationStatus),
				IsVerified:         ct.IsVerified,
			})
		}
		data["contacts"] = resList
	}

	// 3. Query: contact(id: ...)
	if strings.Contains(query, "contact(") {
		idStr := extractParam(query, "id")
		idNum, _ := strconv.ParseUint(idStr, 10, 32)
		var ct models.Contact
		if err := db.Where("id = ? AND user_id = ?", uint(idNum), currentUserID).First(&ct).Error; err == nil {
			data["contact"] = ContactGQL{
				ID:                 fmt.Sprintf("%d", ct.ID),
				UserID:             fmt.Sprintf("%d", ct.UserID),
				Nickname:           ct.Nickname,
				StellarAddress:     ct.StellarAddress,
				Currency:           ct.Currency,
				Email:              ct.Email,
				Notes:              ct.Notes,
				VerificationStatus: string(ct.VerificationStatus),
				IsVerified:         ct.IsVerified,
			}
		} else {
			data["contact"] = nil
		}
	}

	// 4. Query: payments
	if strings.Contains(query, "payments") {
		var payments []models.Payment
		db.Where("sender_id = ? OR recipient_id = ?", currentUserID, currentUserID).Order("created_at DESC").Limit(50).Find(&payments)
		resList := make([]PaymentGQL, 0, len(payments))
		for _, p := range payments {
			resList = append(resList, PaymentGQL{
				ID:               fmt.Sprintf("%d", p.ID),
				SenderID:         fmt.Sprintf("%d", p.SenderID),
				SenderAccount:    p.SenderAccount,
				RecipientID:      fmt.Sprintf("%d", p.RecipientID),
				RecipientAccount: p.RecipientAccount,
				Amount:           p.Amount,
				Currency:         p.Currency,
				Status:           p.Status,
				TxHash:           p.TxHash,
				Fee:              p.Fee,
				CreatedAt:        p.CreatedAt.Format(time.RFC3339),
			})
		}
		data["payments"] = resList
	}

	// 5. Query: exchangeRate
	if strings.Contains(query, "exchangeRate") {
		base := extractParam(query, "base")
		if base == "" {
			base = "USD"
		}
		target := extractParam(query, "target")
		if target == "" {
			target = "EUR"
		}
		data["exchangeRate"] = ExchangeRateGQL{
			Base:      base,
			Target:    target,
			Rate:      0.92,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}
	}

	// 6. Mutation: createContact
	if strings.Contains(query, "createContact") {
		var input CreateContactInput
		if variables != nil && variables["input"] != nil {
			b, _ := json.Marshal(variables["input"])
			json.Unmarshal(b, &input)
		}
		if input.Nickname == "" {
			input.Nickname = extractParam(query, "nickname")
		}
		if input.StellarAddress == "" {
			input.StellarAddress = extractParam(query, "stellarAddress")
		}

		contact := models.Contact{
			UserID:             currentUserID,
			Nickname:           input.Nickname,
			StellarAddress:     input.StellarAddress,
			Currency:           input.Currency,
			Email:              input.Email,
			Notes:              input.Notes,
			VerificationStatus: models.ContactVerificationPending,
		}
		if contact.Currency == "" {
			contact.Currency = "USDC"
		}
		if err := contact.Validate(); err != nil {
			return nil, err
		}
		if err := db.Create(&contact).Error; err != nil {
			return nil, err
		}
		data["createContact"] = ContactGQL{
			ID:                 fmt.Sprintf("%d", contact.ID),
			UserID:             fmt.Sprintf("%d", contact.UserID),
			Nickname:           contact.Nickname,
			StellarAddress:     contact.StellarAddress,
			Currency:           contact.Currency,
			Email:              contact.Email,
			Notes:              contact.Notes,
			VerificationStatus: string(contact.VerificationStatus),
			IsVerified:         contact.IsVerified,
		}
	}

	// 7. Mutation: deleteContact
	if strings.Contains(query, "deleteContact") {
		idStr := extractParam(query, "id")
		idNum, _ := strconv.ParseUint(idStr, 10, 32)
		if err := db.Where("id = ? AND user_id = ?", uint(idNum), currentUserID).Delete(&models.Contact{}).Error; err == nil {
			data["deleteContact"] = true
		} else {
			data["deleteContact"] = false
		}
	}

	// 8. Mutation: createRemittance
	if strings.Contains(query, "createRemittance") {
		if currentUserID == 0 {
			return nil, fmt.Errorf("authentication is required to create a remittance")
		}
		var input CreateRemittanceInput
		if variables == nil || variables["input"] == nil {
			return nil, fmt.Errorf("createRemittance requires an input variable")
		}
		raw, err := json.Marshal(variables["input"])
		if err != nil {
			return nil, fmt.Errorf("invalid createRemittance input: %w", err)
		}
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, fmt.Errorf("invalid createRemittance input: %w", err)
		}
		recipientID, err := strconv.ParseUint(input.RecipientID, 10, 32)
		if err != nil || recipientID == 0 {
			return nil, fmt.Errorf("recipientId must be a positive integer")
		}
		currency := strings.ToUpper(strings.TrimSpace(input.Currency))
		if input.RecipientAccount == "" || input.Amount <= 0 || math.IsNaN(input.Amount) || math.IsInf(input.Amount, 0) || currency == "" {
			return nil, fmt.Errorf("recipientAccount, positive amount, and currency are required")
		}
		amountScale := 100.0
		if currency == "XLM" {
			amountScale = 10_000_000
		}
		amountMinorUnits := math.Round(input.Amount * amountScale)
		if math.IsInf(amountMinorUnits, 0) || amountMinorUnits >= float64(math.MaxInt64) {
			return nil, fmt.Errorf("amount exceeds the supported maximum")
		}

		var sender models.User
		if err := db.First(&sender, currentUserID).Error; err != nil {
			return nil, fmt.Errorf("authenticated sender not found: %w", err)
		}
		if !sender.IsActive || sender.StellarAddress == "" {
			return nil, fmt.Errorf("authenticated sender account is unavailable")
		}
		var payment *models.Payment
		err = db.Transaction(func(tx *gorm.DB) error {
			var createErr error
			payment, _, createErr = services.CreateRemittanceInTx(tx, services.NewFeeService(s.cfg), services.RemittanceCreateParams{
				SenderID:         currentUserID,
				SenderAccount:    sender.StellarAddress,
				RecipientID:      uint(recipientID),
				RecipientAccount: strings.TrimSpace(input.RecipientAccount),
				Amount:           int64(amountMinorUnits),
				AssetCode:        currency,
				TargetCurrency:   strings.ToUpper(strings.TrimSpace(input.TargetCurrency)),
				Notes:            input.Notes,
			})
			return createErr
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create remittance: %w", err)
		}
		data["createRemittance"] = PaymentGQL{
			ID:               fmt.Sprintf("%d", payment.ID),
			SenderID:         fmt.Sprintf("%d", payment.SenderID),
			SenderAccount:    payment.SenderAccount,
			RecipientID:      fmt.Sprintf("%d", payment.RecipientID),
			RecipientAccount: payment.RecipientAccount,
			Amount:           payment.Amount,
			Currency:         payment.Currency,
			Status:           payment.Status,
			Fee:              payment.Fee,
			CreatedAt:        payment.CreatedAt.Format(time.RFC3339),
		}
	}

	return data, nil
}

func extractParam(s, param string) string {
	idx := strings.Index(s, param)
	if idx == -1 {
		return ""
	}
	sub := s[idx+len(param):]
	colon := strings.Index(sub, ":")
	if colon == -1 {
		return ""
	}
	sub = strings.TrimSpace(sub[colon+1:])
	sub = strings.Trim(sub, "\"' ")
	delims := []string{",", " ", ")", "\n", "\t", "}"}
	for _, d := range delims {
		if p := strings.Index(sub, d); p != -1 {
			sub = sub[:p]
		}
	}
	return strings.Trim(sub, "\"' ")
}
