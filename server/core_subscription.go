// Copyright 2022 The Nakama Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/iap"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var ErrSubscriptionsListInvalidCursor = errors.New("subscriptions list cursor invalid")
var ErrSubscriptionNotFound = errors.New("subscription not found")
var ErrSkipNotification = errors.New("skip notification")
var errSubscriptionOwnedByAnotherStore = errors.New("subscription original transaction ID belongs to another store")

type subscriptionsListCursor struct {
	OriginalTransactionId string
	PurchaseTime          *timestamppb.Timestamp
	UserId                string
	IsNext                bool
	After                 time.Time
	Before                time.Time
	Store                 string // String instead of *int since gob decodes a pointer to 0 as nil, losing an Apple store filter.
}

func ListSubscriptions(ctx context.Context, logger *zap.Logger, db *sql.DB, registry *RuntimeIAPProviderRegistry, userID string, limit int, cursor string, after, before time.Time, storeFilter *int) (*api.SubscriptionList, error) {
	var cursorStore string
	if storeFilter != nil {
		cursorStore = strconv.Itoa(*storeFilter)
	}

	var incomingCursor *subscriptionsListCursor
	if cursor != "" {
		cb, err := base64.URLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, ErrSubscriptionsListInvalidCursor
		}
		incomingCursor = &subscriptionsListCursor{}
		if err := gob.NewDecoder(bytes.NewReader(cb)).Decode(incomingCursor); err != nil {
			return nil, ErrSubscriptionsListInvalidCursor
		}
		if userID != "" && userID != incomingCursor.UserId {
			// userID filter was set and has changed, cursor is now invalid
			return nil, ErrSubscriptionsListInvalidCursor
		}
		if !after.Equal(incomingCursor.After) {
			return nil, ErrSubscriptionsListInvalidCursor
		}
		if !before.Equal(incomingCursor.Before) {
			return nil, ErrSubscriptionsListInvalidCursor
		}
		if cursorStore != incomingCursor.Store {
			return nil, ErrSubscriptionsListInvalidCursor
		}
	}

	comparisonOp := "<="
	sortConf := "DESC"
	if incomingCursor != nil && !incomingCursor.IsNext {
		comparisonOp = ">"
		sortConf = "ASC"
	}

	params := make([]any, 0, 6)
	predicateConf := ""
	if incomingCursor != nil {
		if userID == "" {
			predicateConf = fmt.Sprintf(" WHERE (user_id, purchase_time, original_transaction_id) %s ($1, $2, $3)", comparisonOp)
		} else {
			predicateConf = fmt.Sprintf(" WHERE user_id = $1 AND (purchase_time, original_transaction_id) %s ($2, $3)", comparisonOp)
		}
		params = append(params, incomingCursor.UserId, incomingCursor.PurchaseTime.AsTime(), incomingCursor.OriginalTransactionId)
	} else {
		if userID != "" {
			predicateConf = " WHERE user_id = $1"
			params = append(params, userID)
		}
	}

	if !after.IsZero() {
		if len(params) == 0 {
			params = append(params, after)
			predicateConf += fmt.Sprintf(" WHERE purchase_time >= $%v", len(params))
		} else {
			params = append(params, after)
			predicateConf += fmt.Sprintf(" AND purchase_time >= $%v", len(params))
		}
	}
	if !before.IsZero() {
		if len(params) == 0 {
			params = append(params, before)
			predicateConf += fmt.Sprintf(" WHERE purchase_time <= $%v", len(params))
		} else {
			params = append(params, before)
			predicateConf += fmt.Sprintf(" AND purchase_time <= $%v", len(params))
		}
	}
	if storeFilter != nil {
		if len(params) == 0 {
			params = append(params, *storeFilter)
			predicateConf += fmt.Sprintf(" WHERE store = $%v", len(params))
		} else {
			params = append(params, *storeFilter)
			predicateConf += fmt.Sprintf(" AND store = $%v", len(params))
		}
	}

	// Add limit to query.
	if limit > 0 {
		params = append(params, limit+1)
	} else {
		params = append(params, 101) // Default limit to 100 subscriptions if not set
	}

	query := fmt.Sprintf(`
	SELECT
			original_transaction_id,
			user_id,
			product_id,
			store,
			purchase_time,
			create_time,
			update_time,
			expire_time,
			refund_time,
			environment,
			raw_response,
			raw_notification
	FROM
			subscription
	%s
	ORDER BY purchase_time %s LIMIT $%v`, predicateConf, sortConf, len(params))

	rows, err := db.QueryContext(ctx, query, params...)
	if err != nil {
		logger.Error("Error retrieving subscriptions.", zap.Error(err))
		return nil, err
	}
	defer rows.Close()

	var nextCursor *subscriptionsListCursor
	var prevCursor *subscriptionsListCursor
	subscriptions := make([]*api.ValidatedSubscription, 0, limit)

	for rows.Next() {
		var originalTransactionId string
		var dbUserID uuid.UUID
		var productId string
		var store api.StoreProvider
		var purchaseTime pgtype.Timestamptz
		var createTime pgtype.Timestamptz
		var updateTime pgtype.Timestamptz
		var expireTime pgtype.Timestamptz
		var refundTime pgtype.Timestamptz
		var environment api.StoreEnvironment
		var rawResponse string
		var rawNotification string

		if err = rows.Scan(&originalTransactionId, &dbUserID, &productId, &store, &purchaseTime, &createTime, &updateTime, &expireTime, &refundTime, &environment, &rawResponse, &rawNotification); err != nil {
			logger.Error("Error retrieving subscriptions.", zap.Error(err))
			return nil, err
		}

		if len(subscriptions) >= limit {
			nextCursor = &subscriptionsListCursor{
				OriginalTransactionId: originalTransactionId,
				PurchaseTime:          timestamppb.New(purchaseTime.Time),
				UserId:                dbUserID.String(),
				IsNext:                true,
				After:                 after,
				Before:                before,
				Store:                 cursorStore,
			}
			break
		}

		active := false
		if expireTime.Time.After(time.Now()) {
			active = true
		}
		if refundTime.Time.Unix() > 0 {
			active = false
		}

		suid := dbUserID.String()
		if dbUserID.IsNil() {
			suid = ""
		}

		subscription := &api.ValidatedSubscription{
			UserId:                suid,
			ProductId:             productId,
			OriginalTransactionId: originalTransactionId,
			Store:                 store,
			PurchaseTime:          timestamppb.New(purchaseTime.Time),
			CreateTime:            timestamppb.New(createTime.Time),
			UpdateTime:            timestamppb.New(updateTime.Time),
			ExpiryTime:            timestamppb.New(expireTime.Time),
			RefundTime:            timestamppb.New(refundTime.Time),
			Active:                active,
			Environment:           environment,
			ProviderResponse:      rawResponse,
			ProviderNotification:  rawNotification,
		}
		if name := registry.GetName(int(store)); name != "" {
			subscription.Provider = name
		}

		subscriptions = append(subscriptions, subscription)

		if incomingCursor != nil && prevCursor == nil {
			prevCursor = &subscriptionsListCursor{
				OriginalTransactionId: originalTransactionId,
				PurchaseTime:          timestamppb.New(purchaseTime.Time),
				UserId:                dbUserID.String(),
				IsNext:                false,
				After:                 after,
				Before:                before,
				Store:                 cursorStore,
			}
		}
	}
	if err = rows.Err(); err != nil {
		logger.Error("Error retrieving subscriptions.", zap.Error(err))
		return nil, err
	}

	if incomingCursor != nil && !incomingCursor.IsNext {
		if nextCursor != nil && prevCursor != nil {
			nextCursor, nextCursor.IsNext, prevCursor, prevCursor.IsNext = prevCursor, prevCursor.IsNext, nextCursor, nextCursor.IsNext
		} else if nextCursor != nil {
			nextCursor, prevCursor = nil, nextCursor
			prevCursor.IsNext = !prevCursor.IsNext
		} else if prevCursor != nil {
			nextCursor, prevCursor = prevCursor, nil
			nextCursor.IsNext = !nextCursor.IsNext
		}

		slices.Reverse(subscriptions)
	}

	var nextCursorStr string
	if nextCursor != nil {
		cursorBuf := new(bytes.Buffer)
		if err := gob.NewEncoder(cursorBuf).Encode(nextCursor); err != nil {
			logger.Error("Error creating subscriptions list cursor", zap.Error(err))
			return nil, err
		}
		nextCursorStr = base64.URLEncoding.EncodeToString(cursorBuf.Bytes())
	}

	var prevCursorStr string
	if prevCursor != nil {
		cursorBuf := new(bytes.Buffer)
		if err := gob.NewEncoder(cursorBuf).Encode(prevCursor); err != nil {
			logger.Error("Error creating subscriptions list cursor", zap.Error(err))
			return nil, err
		}
		prevCursorStr = base64.URLEncoding.EncodeToString(cursorBuf.Bytes())
	}

	return &api.SubscriptionList{ValidatedSubscriptions: subscriptions, Cursor: nextCursorStr, PrevCursor: prevCursorStr}, nil
}

func ValidateSubscriptionApple(ctx context.Context, logger *zap.Logger, db *sql.DB, userID uuid.UUID, password, receipt string, persist bool) (*api.ValidateSubscriptionResponse, error) {
	tokens := strings.Split(receipt, ".")
	if len(tokens) != 3 {
		// Receipt is not a JWS, fallback to using deprecated verifyReceipt API.
		return validateLegacySubscriptionReceiptApple(ctx, logger, db, httpc, userID, password, receipt, persist)
	}
	// Receipt is a JWS.
	if err := iap.ValidateAppleJwsSignature(receipt); err != nil {
		return nil, err
	}
	seg := tokens[1]
	jsonPayload, err := base64.RawStdEncoding.DecodeString(seg)
	if err != nil {
		return nil, err
	}

	var transactionInfo *runtime.AppleNotificationTransactionInfo
	if err = json.Unmarshal(jsonPayload, &transactionInfo); err != nil {
		return nil, err
	}

	if transactionInfo.ExpiresDate == 0 {
		// This is a purchase transaction.
		return nil, status.Error(codes.FailedPrecondition, "Purchase Receipt. Use the appropriate function instead.")
	}

	env := api.StoreEnvironment_PRODUCTION
	if transactionInfo.Environment == iap.AppleSandboxEnvironment {
		env = api.StoreEnvironment_SANDBOX
	}

	dbSubscription := &storageSubscription{
		userID:                userID,
		originalTransactionId: transactionInfo.OriginalTransactionId,
		store:                 api.StoreProvider_APPLE_APP_STORE,
		productId:             transactionInfo.ProductId,
		purchaseTime:          parseMillisecondUnixTimestamp(transactionInfo.OriginalPurchaseDate),
		environment:           env,
		expireTime:            parseMillisecondUnixTimestamp(transactionInfo.ExpiresDate),
		refundTime:            parseMillisecondUnixTimestamp(transactionInfo.RevocationDate),
	}

	validatedSub := &api.ValidatedSubscription{
		UserId:                userID.String(),
		ProductId:             dbSubscription.productId,
		OriginalTransactionId: dbSubscription.originalTransactionId,
		Store:                 api.StoreProvider_APPLE_APP_STORE,
		PurchaseTime:          timestamppb.New(dbSubscription.purchaseTime),
		Environment:           env,
		ExpiryTime:            timestamppb.New(dbSubscription.expireTime),
		RefundTime:            timestamppb.New(dbSubscription.refundTime),
		Active:                dbSubscription.Active(),
	}

	if !persist {
		// First validated sub is the one with the highest expiry time.
		return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSub}, nil
	}

	receiptJson, err := json.Marshal(map[string]string{"jws": receipt})
	if err != nil {
		logger.Error("Failed to marshal Apple receipt JSON", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error validating Apple JWS receipt")
	}
	dbSubscription.rawResponse = string(receiptJson)

	if err = ExecuteInTx(ctx, db, func(tx *sql.Tx) error {
		if err = upsertSubscription(ctx, tx, dbSubscription); err != nil {
			return err
		}
		return nil
	}); err != nil {
		if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
			logger.Warn("Apple original transaction ID belongs to another store, not storing.", zap.String("original_transaction_id", dbSubscription.originalTransactionId))
			return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSub}, nil
		}
		logger.Error("Failed to validate apple jws subscription receipt", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to validate apple jws subscription receipt")
	}

	suid := dbSubscription.userID.String()
	if dbSubscription.userID.IsNil() {
		suid = ""
	}

	// Upsert may have updated storageSub values.
	validatedSub.UserId = suid
	validatedSub.CreateTime = timestamppb.New(dbSubscription.createTime)
	validatedSub.UpdateTime = timestamppb.New(dbSubscription.updateTime)
	validatedSub.ExpiryTime = timestamppb.New(dbSubscription.expireTime)
	validatedSub.RefundTime = timestamppb.New(dbSubscription.refundTime)
	validatedSub.ProviderNotification = dbSubscription.rawNotification
	validatedSub.Active = dbSubscription.Active()
	validatedSub.ProviderResponse = "" // Do not set for jws validation; no point in returning the incoming receipt.

	return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSub}, nil
}

func validateLegacySubscriptionReceiptApple(ctx context.Context, logger *zap.Logger, db *sql.DB, httpc *http.Client, userID uuid.UUID, password, receipt string, persist bool) (*api.ValidateSubscriptionResponse, error) {
	if password == "" {
		return nil, status.Error(codes.FailedPrecondition, "Apple IAP is not configured.")
	}

	validation, raw, err := iap.ValidateLegacyReceiptApple(ctx, httpc, password, receipt)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			if vErr, ok := errors.AsType[*iap.ValidationError](err); ok {
				logger.Debug("Error validating Apple receipt", zap.Error(vErr.Err), zap.Int("status_code", vErr.StatusCode), zap.String("payload", vErr.Payload))
				return nil, vErr
			}
			logger.Error("Error validating Apple receipt", zap.Error(err))
		}
		return nil, err
	}

	if validation.Status != iap.AppleReceiptIsValid {
		if validation.IsRetryable {
			return nil, status.Error(codes.Unavailable, "Apple IAP verification is currently unavailable. Try again later.")
		}
		return nil, status.Error(codes.FailedPrecondition, fmt.Sprintf("Invalid Receipt. Status: %d", validation.Status))
	}

	env := api.StoreEnvironment_PRODUCTION
	if validation.Environment == iap.AppleSandboxEnvironment {
		env = api.StoreEnvironment_SANDBOX
	}

	validatedSubs := make([]*api.ValidatedSubscription, 0)
	for _, latestReceiptInfo := range validation.LatestReceiptInfo {
		if latestReceiptInfo.ExpiresDateMs == "" {
			// Not a subscription, skip.
			continue
		}

		purchaseTimeUnix, err := strconv.ParseInt(latestReceiptInfo.OriginalPurchaseDateMs, 10, 64)
		if err != nil {
			return nil, err
		}

		expireTimeIntUnix, err := strconv.ParseInt(latestReceiptInfo.ExpiresDateMs, 10, 64)
		if err != nil {
			return nil, err
		}

		expireTime := parseMillisecondUnixTimestamp(expireTimeIntUnix)
		purchaseTime := parseMillisecondUnixTimestamp(purchaseTimeUnix)

		active := false
		if expireTime.After(time.Now()) {
			active = true
		}

		validatedSub := &api.ValidatedSubscription{
			UserId:                userID.String(),
			ProductId:             latestReceiptInfo.ProductId,
			OriginalTransactionId: latestReceiptInfo.OriginalTransactionId,
			Store:                 api.StoreProvider_APPLE_APP_STORE,
			PurchaseTime:          timestamppb.New(purchaseTime),
			Environment:           env,
			Active:                active,
			ExpiryTime:            timestamppb.New(expireTime),
			ProviderResponse:      string(raw),
		}

		validatedSubs = append(validatedSubs, validatedSub)
	}
	if len(validatedSubs) == 0 {
		// Receipt is for a purchase (or otherwise has no subscriptions for any reason) so ValidatePurchaseApple should be used instead.
		return nil, status.Error(codes.FailedPrecondition, "Purchase Receipt. Use the appropriate function instead.")
	}

	if !persist {
		// First validated sub is the one with the highest expiry time.
		return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSubs[0]}, nil
	}

	err = ExecuteInTx(ctx, db, func(tx *sql.Tx) error {
		for _, sub := range validatedSubs {
			storageSub := &storageSubscription{
				userID:                userID,
				store:                 api.StoreProvider_APPLE_APP_STORE,
				productId:             sub.ProductId,
				originalTransactionId: sub.OriginalTransactionId,
				purchaseTime:          sub.PurchaseTime.AsTime(),
				environment:           env,
				expireTime:            sub.ExpiryTime.AsTime(),
				rawResponse:           string(raw),
			}

			if err = upsertSubscription(ctx, tx, storageSub); err != nil {
				if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
					logger.Warn("Apple original transaction ID belongs to another store, not storing.", zap.String("original_transaction_id", storageSub.originalTransactionId))
					continue
				}
				return err
			}

			suid := storageSub.userID.String()
			if storageSub.userID.IsNil() {
				suid = ""
			}

			sub.UserId = suid
			sub.CreateTime = timestamppb.New(storageSub.createTime)
			sub.UpdateTime = timestamppb.New(storageSub.updateTime)
			sub.ProviderResponse = storageSub.rawResponse
			sub.ProviderNotification = storageSub.rawNotification
		}

		return nil
	})
	if err != nil {
		logger.Error("Failed to upsert Apple subscription receipt", zap.Error(err))
		return nil, err
	}

	// First validated sub is the one with the highest expiry time.
	return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSubs[0]}, nil
}

func ValidateSubscriptionGoogle(ctx context.Context, logger *zap.Logger, db *sql.DB, userID uuid.UUID, config *IAPGoogleConfig, receipt string, persist bool) (*api.ValidateSubscriptionResponse, error) {
	gResponse, gReceipt, rawResponse, err := iap.ValidateSubscriptionReceiptGoogle(ctx, httpc, config.ClientEmail, config.PrivateKey, receipt)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			if vErr, ok := errors.AsType[*iap.ValidationError](err); ok {
				logger.Error("Error validating Google receipt", zap.Error(vErr.Err), zap.Int("status_code", vErr.StatusCode), zap.String("payload", vErr.Payload))
				return nil, vErr
			}
			logger.Error("Error validating Google receipt", zap.Error(err))
		}
		return nil, err
	}

	if len(gResponse.LineItems) == 0 {
		logger.Warn("Google subscription receipt has no line items", zap.String("purchase_token", gReceipt.PurchaseToken))
		return nil, status.Error(codes.FailedPrecondition, "Invalid Receipt. No subscriptions found.")
	}

	purchaseEnv := api.StoreEnvironment_PRODUCTION
	if gResponse.TestPurchase != nil {
		purchaseEnv = api.StoreEnvironment_SANDBOX
	}

	storageSub := &storageSubscription{
		originalTransactionId: gReceipt.PurchaseToken,
		userID:                userID,
		store:                 api.StoreProvider_GOOGLE_PLAY_STORE,
		productId:             gReceipt.ProductID,
		purchaseTime:          parseMillisecondUnixTimestamp(gReceipt.PurchaseTime),
		environment:           purchaseEnv,
		expireTime:            gResponse.LineItems[0].ExpiryTime,
		rawResponse:           string(rawResponse),
	}

	if gResponse.LinkedPurchaseToken != "" {
		// https://medium.com/androiddevelopers/implementing-linkedpurchasetoken-correctly-to-prevent-duplicate-subscriptions-82dfbf7167da
		storageSub.originalTransactionId = gResponse.LinkedPurchaseToken
	}

	validatedSub := &api.ValidatedSubscription{
		UserId:                userID.String(),
		ProductId:             storageSub.productId,
		OriginalTransactionId: storageSub.originalTransactionId,
		Store:                 storageSub.store,
		PurchaseTime:          timestamppb.New(storageSub.purchaseTime),
		Environment:           storageSub.environment,
		ExpiryTime:            timestamppb.New(storageSub.expireTime),
		ProviderResponse:      storageSub.rawResponse,
		ProviderNotification:  storageSub.rawNotification,
	}

	if !persist {
		return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSub}, nil
	}

	if err = ExecuteInTx(ctx, db, func(tx *sql.Tx) error {
		return upsertSubscription(ctx, tx, storageSub)
	}); err != nil {
		if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
			logger.Warn("Google original transaction ID belongs to another store, not storing.", zap.String("original_transaction_id", storageSub.originalTransactionId))
			return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSub}, nil
		}
		logger.Error("Failed to upsert Google subscription receipt", zap.Error(err))
		return nil, err
	}

	suid := storageSub.userID.String()
	if storageSub.userID.IsNil() {
		suid = ""
	}

	validatedSub.UserId = suid
	validatedSub.CreateTime = timestamppb.New(storageSub.createTime)
	validatedSub.UpdateTime = timestamppb.New(storageSub.updateTime)
	validatedSub.ProviderResponse = storageSub.rawResponse
	validatedSub.ProviderNotification = storageSub.rawNotification
	validatedSub.Active = gResponse.LineItems[0].ExpiryTime.After(time.Now()) && validatedSub.RefundTime.AsTime().IsZero()

	return &api.ValidateSubscriptionResponse{ValidatedSubscription: validatedSub}, nil
}

func ValidateSubscription(ctx context.Context, logger *zap.Logger, db *sql.DB, registry *RuntimeIAPProviderRegistry, userID uuid.UUID, traceID, providerName string, payload, overrides map[string]any, persist bool) (*api.ValidateIAPSubscriptionResponse, error) {
	provider := registry.Get(providerName)
	if provider == nil {
		return nil, status.Error(codes.InvalidArgument, "IAP provider not found: "+providerName)
	}

	subscriptions, err, code := provider.validateSubscription(ctx, traceID, payload, overrides)
	if err != nil {
		return nil, status.Error(code, err.Error())
	}

	if len(subscriptions) == 0 {
		logger.Warn("IAP provider returned no subscriptions.", zap.String("provider", provider.name))
		return nil, status.Error(codes.FailedPrecondition, "Invalid Receipt. No subscriptions found.")
	}

	// Every subscription is stored in the order the provider listed them, repeats included, so the last
	// entry for an original transaction ID is the one that stays, as with Apple's legacy receipts. The caller
	// gets that entry back for each original transaction ID, in the order the IDs first appeared.
	storageSubs := make([]*storageSubscription, 0, len(subscriptions))
	latestSubs := make([]*storageSubscription, 0, len(subscriptions))
	latestSubSet := make(map[string]int, len(subscriptions))
	for _, subscription := range subscriptions {
		if subscription == nil || subscription.OriginalTransactionId == "" {
			logger.Error("IAP provider returned a subscription without an original transaction ID.", zap.String("provider", provider.name))
			return nil, status.Error(codes.FailedPrecondition, "Invalid Receipt. Original transaction ID is required.")
		}

		refundTime := subscription.RefundTime
		if refundTime.IsZero() {
			refundTime = time.Unix(0, 0)
		}
		storageSub := &storageSubscription{
			userID:                userID,
			originalTransactionId: subscription.OriginalTransactionId,
			store:                 api.StoreProvider(provider.storeCode),
			productId:             subscription.ProductId,
			purchaseTime:          subscription.PurchaseTime,
			environment:           subscription.Environment,
			expireTime:            subscription.ExpiryTime,
			refundTime:            refundTime,
			rawResponse:           subscription.RawResponse,
		}
		storageSubs = append(storageSubs, storageSub)
		if i, found := latestSubSet[storageSub.originalTransactionId]; found {
			latestSubs[i] = storageSub
			continue
		}
		latestSubSet[storageSub.originalTransactionId] = len(latestSubs)
		latestSubs = append(latestSubs, storageSub)
	}

	if persist {
		if err = ExecuteInTx(ctx, db, func(tx *sql.Tx) error {
			for _, sub := range storageSubs {
				if err := upsertSubscription(ctx, tx, sub); err != nil {
					if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
						logger.Warn("IAP provider original transaction ID belongs to another store, not storing.", zap.String("provider", provider.name), zap.String("original_transaction_id", sub.originalTransactionId))
						continue
					}
					return err
				}
			}
			return nil
		}); err != nil {
			if !errors.Is(err, context.Canceled) {
				logger.Error("Error storing subscription from provider", zap.String("provider", provider.name), zap.Error(err))
			}
			return nil, err
		}
	}

	validatedSubs := make([]*api.ValidatedSubscription, 0, len(latestSubs))
	for _, sub := range latestSubs {
		validatedSub := &api.ValidatedSubscription{
			UserId:                userID.String(),
			ProductId:             sub.productId,
			OriginalTransactionId: sub.originalTransactionId,
			Store:                 sub.store,
			Provider:              provider.name,
			PurchaseTime:          timestamppb.New(sub.purchaseTime),
			Environment:           sub.environment,
			ExpiryTime:            timestamppb.New(sub.expireTime),
			RefundTime:            timestamppb.New(sub.refundTime),
			ProviderResponse:      sub.rawResponse,
			Active:                sub.Active(),
		}
		if !sub.createTime.IsZero() {
			validatedSub.UserId = sub.userID.String()
			if sub.userID.IsNil() {
				validatedSub.UserId = ""
			}
			validatedSub.CreateTime = timestamppb.New(sub.createTime)
			validatedSub.UpdateTime = timestamppb.New(sub.updateTime)
			validatedSub.ProviderNotification = sub.rawNotification
		}
		validatedSubs = append(validatedSubs, validatedSub)
	}

	return &api.ValidateIAPSubscriptionResponse{Subscription: validatedSubs}, nil
}

func GetSubscriptionByProductId(ctx context.Context, logger *zap.Logger, db *sql.DB, registry *RuntimeIAPProviderRegistry, userID, productID string) (*api.ValidatedSubscription, error) {
	var originalTransactionId string
	var dbUserID uuid.UUID
	var dbProductID string
	var store api.StoreProvider
	var purchaseTime pgtype.Timestamptz
	var createTime pgtype.Timestamptz
	var updateTime pgtype.Timestamptz
	var expireTime pgtype.Timestamptz
	var environment api.StoreEnvironment
	var rawResponse string
	var rawNotification string

	if err := db.QueryRowContext(ctx, `
SELECT
    original_transaction_id,
    user_id,
    product_id,
    store,
    purchase_time,
    create_time,
    update_time,
    expire_time,
    environment,
    raw_response,
    raw_notification
FROM
    subscription
WHERE
    user_id = $1 AND
    product_id = $2
`, userID, productID).Scan(&originalTransactionId, &dbUserID, &dbProductID, &store, &purchaseTime, &createTime, &updateTime, &expireTime, &environment, &rawResponse, &rawNotification); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSubscriptionNotFound
		}
		logger.Error("Failed to get subscription", zap.Error(err))
		return nil, err
	}

	active := false
	if expireTime.Time.After(time.Now()) {
		active = true
	}

	suid := dbUserID.String()
	if dbUserID.IsNil() {
		suid = ""
	}

	subscription := &api.ValidatedSubscription{
		UserId:                suid,
		ProductId:             productID,
		OriginalTransactionId: originalTransactionId,
		Store:                 store,
		PurchaseTime:          timestamppb.New(purchaseTime.Time),
		CreateTime:            timestamppb.New(createTime.Time),
		UpdateTime:            timestamppb.New(updateTime.Time),
		Environment:           environment,
		ExpiryTime:            timestamppb.New(expireTime.Time),
		Active:                active,
		ProviderResponse:      rawResponse,
		ProviderNotification:  rawNotification,
	}
	if name := registry.GetName(int(store)); name != "" {
		subscription.Provider = name
	}

	return subscription, nil
}

func getSubscriptionByOriginalTransactionId(ctx context.Context, logger *zap.Logger, db *sql.DB, registry *RuntimeIAPProviderRegistry, originalTransactionId string) (*api.ValidatedSubscription, error) {
	var (
		dbUserId                uuid.UUID
		dbStore                 api.StoreProvider
		dbOriginalTransactionId string
		dbCreateTime            pgtype.Timestamptz
		dbUpdateTime            pgtype.Timestamptz
		dbExpireTime            pgtype.Timestamptz
		dbPurchaseTime          pgtype.Timestamptz
		dbRefundTime            pgtype.Timestamptz
		dbProductId             string
		dbEnvironment           api.StoreEnvironment
		dbRawResponse           string
		dbRawNotification       string
	)

	err := db.QueryRowContext(ctx, `
		SELECT
		    user_id,
				store,
				original_transaction_id,
				create_time,
				update_time,
				expire_time,
				purchase_time,
				refund_time,
				product_id,
				environment,
				raw_response,
				raw_notification
		FROM subscription
		WHERE original_transaction_id = $1
`, originalTransactionId).Scan(&dbUserId, &dbStore, &dbOriginalTransactionId, &dbCreateTime, &dbUpdateTime, &dbExpireTime, &dbPurchaseTime, &dbRefundTime, &dbProductId, &dbEnvironment, &dbRawResponse, &dbRawNotification)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Not found
			return nil, nil
		}
		logger.Error("Failed to get subscription", zap.Error(err))
		return nil, err
	}

	active := false
	if dbExpireTime.Time.After(time.Now()) && dbRefundTime.Time.Unix() == 0 {
		active = true
	}

	suid := dbUserId.String()
	if dbUserId.IsNil() {
		suid = ""
	}

	subscription := &api.ValidatedSubscription{
		UserId:                suid,
		ProductId:             dbProductId,
		OriginalTransactionId: dbOriginalTransactionId,
		Store:                 dbStore,
		PurchaseTime:          timestamppb.New(dbPurchaseTime.Time),
		CreateTime:            timestamppb.New(dbCreateTime.Time),
		UpdateTime:            timestamppb.New(dbUpdateTime.Time),
		Environment:           dbEnvironment,
		ExpiryTime:            timestamppb.New(dbExpireTime.Time),
		RefundTime:            timestamppb.New(dbRefundTime.Time),
		ProviderResponse:      dbRawResponse,
		ProviderNotification:  dbRawNotification,
		Active:                active,
	}
	if name := registry.GetName(int(dbStore)); name != "" {
		subscription.Provider = name
	}

	return subscription, nil
}

type storageSubscription struct {
	originalTransactionId string
	userID                uuid.UUID
	store                 api.StoreProvider
	productId             string
	purchaseTime          time.Time
	createTime            time.Time // Set by upsertSubscription
	updateTime            time.Time // Set by upsertSubscription
	refundTime            time.Time
	environment           api.StoreEnvironment
	expireTime            time.Time
	rawResponse           string
	rawNotification       string
}

func (s *storageSubscription) Active() bool {
	if s.expireTime.After(time.Now()) && s.refundTime.Unix() == 0 {
		return true
	}

	return false
}

func upsertSubscription(ctx context.Context, db *sql.Tx, sub *storageSubscription) error {
	if sub.refundTime.IsZero() {
		// Refund time not set, init as default value.
		sub.refundTime = time.Unix(0, 0)
	}

	// Reconcile with the stored subscription, a renewal shares the original transaction ID of the transactions before it.
	var (
		dbStore      api.StoreProvider
		dbProductId  string
		dbExpireTime pgtype.Timestamptz
		dbRefundTime pgtype.Timestamptz
	)
	err := db.QueryRowContext(ctx, "SELECT store, product_id, expire_time, refund_time FROM subscription WHERE original_transaction_id = $1 FOR UPDATE", sub.originalTransactionId).Scan(&dbStore, &dbProductId, &dbExpireTime, &dbRefundTime)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case dbStore != sub.store:
		return errSubscriptionOwnedByAnotherStore
	case sub.store == api.StoreProvider_APPLE_APP_STORE && sub.refundTime.Unix() != 0 && sub.expireTime.Before(dbExpireTime.Time):
		// A refund of an earlier Apple transaction, keep the newer period, which was paid for separately.
		// The stored expiry may include a billing grace period extension, so a refund of the latest transaction while in
		// grace period is also treated as an earlier one, and access is kept until the grace period ends. This is accepted.
		sub.productId = dbProductId
		sub.expireTime = dbExpireTime.Time
		sub.refundTime = dbRefundTime.Time
	}

	query := `
INSERT
INTO
    subscription
        (
						user_id,
						store,
						original_transaction_id,
						product_id,
						purchase_time,
						environment,
						expire_time,
						raw_response,
						raw_notification,
						refund_time
        )
VALUES
    ($1, $2, $3, $4, $5, $6, $7, to_jsonb(coalesce(nullif($8, ''), '{}')), to_jsonb(coalesce(nullif($9, ''), '{}')), $10)
ON CONFLICT
    (original_transaction_id)
DO
	UPDATE SET
		product_id = $4,
		expire_time = $7,
		update_time = now(),
		raw_response = coalesce(to_jsonb(nullif($8, '')), subscription.raw_response::jsonb),
		raw_notification = coalesce(to_jsonb(nullif($9, '')), subscription.raw_notification::jsonb),
		-- Not a newer period, so an earlier refund still applies. Done here rather than in the reconciliation above so it
		-- also holds against a concurrent first insert, which the SELECT ... FOR UPDATE cannot lock.
		refund_time = CASE
			WHEN EXCLUDED.refund_time = '1970-01-01 00:00:00+00'
				AND EXCLUDED.expire_time <= subscription.expire_time
			THEN subscription.refund_time
			ELSE EXCLUDED.refund_time
		END
	WHERE
		subscription.store = EXCLUDED.store
RETURNING
    user_id, create_time, update_time, expire_time, refund_time, raw_response, raw_notification
`
	var (
		userID          uuid.UUID
		createTime      pgtype.Timestamptz
		updateTime      pgtype.Timestamptz
		expireTime      pgtype.Timestamptz
		refundTime      pgtype.Timestamptz
		rawResponse     string
		rawNotification string
	)
	if err := db.QueryRowContext(
		ctx,
		query,
		sub.userID,
		sub.store,
		sub.originalTransactionId,
		sub.productId,
		sub.purchaseTime,
		sub.environment,
		sub.expireTime,
		sub.rawResponse,
		sub.rawNotification,
		sub.refundTime,
	).Scan(&userID, &createTime, &updateTime, &expireTime, &refundTime, &rawResponse, &rawNotification); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// The conflict update's store predicate rejected the row: another store owns this original transaction ID.
			return errSubscriptionOwnedByAnotherStore
		}
		return err
	}

	sub.userID = userID
	sub.createTime = createTime.Time
	sub.updateTime = updateTime.Time
	sub.expireTime = expireTime.Time
	sub.refundTime = refundTime.Time
	sub.rawResponse = rawResponse
	sub.rawNotification = rawNotification

	return nil
}

type appleNotificationSigned struct {
	SignedPayload string `json:"signedPayload"`
}

// Reference: https://developer.apple.com/documentation/appstoreservernotifications/responsebodyv2decodedpayload
// The data, summary, and externalPurchaseToken fields are mutually exclusive. The payload contains only one of these fields.
type appleNotificationPayload struct {
	NotificationType      string                         `json:"notificationType"`      // The in-app purchase event for which the App Store sends this version 2 notification.
	Subtype               string                         `json:"subtype"`               // Additional information that identifies the notification event. The subtype field is present only for specific version 2 notifications.
	Data                  *runtime.AppleNotificationData `json:"data"`                  // The object that contains the app metadata and signed renewal and transaction information.
	Summary               *appleNotificationSummary      `json:"summary"`               // The summary data that appears when the App Store server completes your request to extend a subscription renewal date for eligible subscribers. For more information, see Extend Subscription Renewal Dates for All Active Subscribers.
	ExternalPurchaseToken *appleExternalPurchaseToken    `json:"externalPurchaseToken"` // This field appears when the notificationType is EXTERNAL_PURCHASE_TOKEN.
	Version               string                         `json:"version"`               // The App Store Server Notification version number, "2.0".
	SignedDate            int64                          `json:"signedDate"`            // The UNIX time, in milliseconds, that the App Store signed the JSON Web Signature data.
	NotificationUUID      string                         `json:"notificationUUID"`      // A unique identifier for the notification. Use this value to identify a duplicate notification.
}

type appleNotificationSummary struct {
	RequestIdentifier      string   `json:"requestIdentifier"`      // The UUID that represents a specific request to extend a subscription renewal date. This value matches the value you initially specify in the requestIdentifier when you call Extend Subscription Renewal Dates for All Active Subscribers in the App Store Server API.
	Environment            string   `json:"environment"`            // The server environment that the notification applies to, either sandbox or production.
	AppAppleId             string   `json:"appAppleId"`             // The unique identifier of the app that the notification applies to. This property is available for apps that users download from the App Store. It isn’t present in the sandbox environment.
	BundleId               string   `json:"bundleId"`               // The bundle identifier of the app.
	ProductId              string   `json:"productId"`              // The product identifier of the auto-renewable subscription that the subscription-renewal-date extension applies to.
	StorefrontCountryCodes []string `json:"storefrontCountryCodes"` // A list of country codes that limits the App Store’s attempt to apply the subscription-renewal-date extension. If this list isn’t present, the subscription-renewal-date extension applies to all storefronts.
	FailedCount            int64    `json:"failedCount"`            // The final count of subscriptions that fail to receive a subscription-renewal-date extension.
	SucceededCount         int64    `json:"succeededCount"`         // The final count of subscriptions that successfully receive a subscription-renewal-date extension.
}

type appleExternalPurchaseToken struct {
	ExternalPurchaseId  string `json:"externalPurchaseId"`  // The unique identifier of the token. Use this value to report tokens and their associated transactions in the Send External Purchase Report endpoint.
	TokenCreationDate   int64  `json:"tokenCreationDate"`   // The UNIX time, in milliseconds, when the system created the token.
	AppAppleId          string `json:"appAppleId"`          // The app Apple ID for which the system generated the token.
	BundleId            string `json:"bundleId"`            // The bundle ID of the app for which the system generated the token.
	TokenExpirationDate int64  `json:"tokenExpirationDate"` // The UNIX time, in milliseconds, when a token expires. This field is present only for custom link tokens.
	TokenType           string `json:"tokenType"`           // The custom link token type, either SERVICES or ACQUISITION. This field is present only for custom link tokens.
}

// Store providers notification callback handler functions
func appleNotificationHandler(logger *zap.Logger, db *sql.DB, purchaseNotificationCallback RuntimePurchaseNotificationAppleFunction, subscriptionNotificationCallback RuntimeSubscriptionNotificationAppleFunction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				logger.Warn("App Store notification body is too large", zap.Error(err))
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			logger.Error("Failed to decode App Store notification body", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer r.Body.Close()

		var signedNotificationPayload *appleNotificationSigned
		if err := json.Unmarshal(body, &signedNotificationPayload); err != nil {
			logger.Error("Failed to unmarshal App Store notification", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		logger.Debug("Apple IAP notification received", zap.Any("notification_payload", signedNotificationPayload))

		notificationPayload, notificationData, err := decodeAppleNotificationSignedPayload(signedNotificationPayload)
		if err != nil {
			logger.Error("Failed to decode App Store notification payload", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		switch notificationType := strings.ToUpper(notificationPayload.NotificationType); notificationType {
		case "DID_RENEW", "SUBSCRIBED", "DID_CHANGE_RENEWAL_PREF", "OFFER_REDEEMED", "RENEWAL_EXTENDED":
			// These notification types only relate to subscriptions.
			transactionInfo := notificationData.TransactionInfo
			if transactionInfo == nil {
				logger.Warn("No transaction info available for Apple IAP notification type", zap.String("notification_type", notificationType),
					zap.Bool("transaction_info_present", transactionInfo != nil))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			uid := uuid.Nil
			if transactionInfo.AppAccountToken != "" {
				tokenUID, err := uuid.FromString(transactionInfo.AppAccountToken)
				if err != nil {
					logger.Warn("App Store subscription notification AppAccountToken is an invalid uuid", zap.String("app_account_token", transactionInfo.AppAccountToken), zap.Error(err), zap.String("payload", string(body)))
				} else {
					uid = tokenUID
				}
			}

			env := api.StoreEnvironment_PRODUCTION
			if transactionInfo.Environment == iap.AppleSandboxEnvironment {
				env = api.StoreEnvironment_SANDBOX
			}

			if uid.IsNil() {
				// No user ID was found in receipt, lookup a validated subscription.
				s, err := getSubscriptionByOriginalTransactionId(r.Context(), logger, db, nil, transactionInfo.OriginalTransactionId)
				if err != nil || s == nil {
					w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
					return
				}
				if s.UserId != "" {
					uid = uuid.Must(uuid.FromString(s.UserId))
				}
			}

			sub := &storageSubscription{
				userID:                uid,
				originalTransactionId: transactionInfo.OriginalTransactionId,
				store:                 api.StoreProvider_APPLE_APP_STORE,
				productId:             transactionInfo.ProductId,
				purchaseTime:          parseMillisecondUnixTimestamp(transactionInfo.OriginalPurchaseDate),
				environment:           env,
				expireTime:            parseMillisecondUnixTimestamp(transactionInfo.ExpiresDate),
				rawNotification:       string(body),
				refundTime:            parseMillisecondUnixTimestamp(transactionInfo.RevocationDate),
			}

			if err = ExecuteInTx(r.Context(), db, func(tx *sql.Tx) error {
				if err = upsertSubscription(r.Context(), tx, sub); err != nil {
					if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
						logger.Warn("App Store notification original transaction ID belongs to another store", zap.String("original_transaction_id", sub.originalTransactionId))
						return ErrSkipNotification
					}
					if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
						// User id was not found, ignore this notification
						return ErrSkipNotification
					}
					return err
				}
				return nil
			}); err != nil {
				if errors.Is(err, ErrSkipNotification) {
					w.WriteHeader(http.StatusOK)
					return
				}
				logger.Error("Failed to store App Store notification subscription data", zap.Error(err))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			active := false
			if sub.expireTime.After(time.Now()) && sub.refundTime.Unix() == 0 {
				active = true
			}

			var suid string
			if !sub.userID.IsNil() {
				suid = sub.userID.String()
			}

			nType := appleSubscriptionNotificationType(notificationType, notificationPayload.Subtype)
			if nType != 0 && subscriptionNotificationCallback != nil {
				validatedSub := &api.ValidatedSubscription{
					UserId:                suid,
					ProductId:             sub.productId,
					OriginalTransactionId: sub.originalTransactionId,
					Store:                 api.StoreProvider_APPLE_APP_STORE,
					PurchaseTime:          timestamppb.New(sub.purchaseTime),
					CreateTime:            timestamppb.New(sub.createTime),
					UpdateTime:            timestamppb.New(sub.updateTime),
					Environment:           env,
					ExpiryTime:            timestamppb.New(sub.expireTime),
					RefundTime:            timestamppb.New(sub.refundTime),
					ProviderResponse:      sub.rawResponse,
					ProviderNotification:  sub.rawNotification,
					Active:                active,
				}

				if err = subscriptionNotificationCallback(r.Context(), nType, validatedSub, notificationData); err != nil {
					logger.Error("Error invoking Apple IAP subscription notification function", zap.Error(err), zap.String("notification_type", nType.String()), zap.String("notification_payload", string(body)))
					w.WriteHeader(http.StatusOK)
					return
				}
			}

		case "EXPIRED", "DID_CHANGE_RENEWAL_STATUS", "DID_FAIL_TO_RENEW", "GRACE_PERIOD_EXPIRED", "REVOKE":
			// These only apply to subscriptions that have changed auto-renewal status, expired, failed to renew or have been revoked (family sharing, organization or group).
			// These should all contain RenewalInfo but may not contain TransactionInfo.
			renewalInfo := notificationData.RenewalInfo
			transactionInfo := notificationData.TransactionInfo
			if renewalInfo == nil {
				if notificationType == "REVOKE" {
					// Family Sharing revocations of non-consumable purchases carry no renewal info.
					logger.Debug("Skipping Apple IAP REVOKE notification for a non-subscription purchase", zap.String("payload", string(body)))
					w.WriteHeader(http.StatusOK)
					return
				}
				logger.Warn("No renewal info for this Apple IAP notification type", zap.String("notification_type", notificationType))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			uid := uuid.Nil
			if renewalInfo.AppAccountToken != "" {
				tokenUID, err := uuid.FromString(renewalInfo.AppAccountToken)
				if err != nil {
					logger.Warn("App Store subscription notification AppAccountToken is an invalid uuid", zap.String("app_account_token", renewalInfo.AppAccountToken), zap.Error(err), zap.String("payload", string(body)))
				} else {
					uid = tokenUID
				}
			} else {
				s, err := getSubscriptionByOriginalTransactionId(r.Context(), logger, db, nil, renewalInfo.OriginalTransactionId)
				if err != nil {
					logger.Error("Failed to get subscription by original transaction id", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
					return
				} else if s == nil || s.UserId == "" {
					// No subscription found, we don't have a valid userID. We do not want to upsert or run the hook.
					logger.Warn("No userId found for this Apple IAP notification", zap.String("notification_type", notificationType), zap.Any("payload", notificationData))
					w.WriteHeader(http.StatusOK)
					return
				}
				uid = uuid.Must(uuid.FromString(s.UserId))
			}

			env := api.StoreEnvironment_PRODUCTION
			if renewalInfo.Environment == iap.AppleSandboxEnvironment {
				env = api.StoreEnvironment_SANDBOX
			}

			// Prefer the expiry of the latest transaction, falling back to the renewal date when it's not present.
			// Access is extended until the end of the billing grace period, if any.
			expiryTime := parseMillisecondUnixTimestamp(renewalInfo.RenewalDate)
			var purchaseTime, refundTime time.Time
			if transactionInfo != nil {
				if transactionInfo.ExpiresDate != 0 {
					expiryTime = parseMillisecondUnixTimestamp(transactionInfo.ExpiresDate)
				}
				purchaseTime = parseMillisecondUnixTimestamp(transactionInfo.OriginalPurchaseDate)
				if transactionInfo.RevocationDate != 0 {
					refundTime = parseMillisecondUnixTimestamp(transactionInfo.RevocationDate)
				}
			}
			if renewalInfo.GracePeriodExpiresDate != 0 {
				if graceExpiryTime := parseMillisecondUnixTimestamp(renewalInfo.GracePeriodExpiresDate); graceExpiryTime.After(expiryTime) {
					expiryTime = graceExpiryTime
				}
			}

			sub := &storageSubscription{
				userID:                uid,
				originalTransactionId: renewalInfo.OriginalTransactionId,
				store:                 api.StoreProvider_APPLE_APP_STORE,
				productId:             renewalInfo.ProductId,
				purchaseTime:          purchaseTime,
				environment:           env,
				expireTime:            expiryTime,
				rawNotification:       string(body),
				refundTime:            refundTime,
			}
			if transactionInfo != nil && transactionInfo.ProductId != "" {
				// The renewal info product may differ from the current one if a downgrade is pending.
				sub.productId = transactionInfo.ProductId
			}

			if err = ExecuteInTx(r.Context(), db, func(tx *sql.Tx) error {
				if err = upsertSubscription(r.Context(), tx, sub); err != nil {
					if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
						logger.Warn("App Store notification original transaction ID belongs to another store", zap.String("original_transaction_id", sub.originalTransactionId))
						return ErrSkipNotification
					}
					if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
						// User id was not found, ignore this notification
						return ErrSkipNotification
					}
					return err
				}
				return nil
			}); err != nil {
				if errors.Is(err, ErrSkipNotification) {
					w.WriteHeader(http.StatusOK)
					return
				}
				logger.Error("Failed to store App Store notification subscription data", zap.Error(err))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			active := false
			if sub.expireTime.After(time.Now()) && sub.refundTime.Unix() == 0 {
				active = true
			}

			var suid string
			if !sub.userID.IsNil() {
				suid = sub.userID.String()
			}

			nType := appleSubscriptionNotificationType(notificationType, notificationPayload.Subtype)
			if nType != 0 && subscriptionNotificationCallback != nil {
				validatedSub := &api.ValidatedSubscription{
					UserId:                suid,
					ProductId:             sub.productId,
					OriginalTransactionId: sub.originalTransactionId,
					Store:                 api.StoreProvider_APPLE_APP_STORE,
					PurchaseTime:          timestamppb.New(sub.purchaseTime),
					CreateTime:            timestamppb.New(sub.createTime),
					UpdateTime:            timestamppb.New(sub.updateTime),
					Environment:           env,
					ExpiryTime:            timestamppb.New(sub.expireTime),
					RefundTime:            timestamppb.New(sub.refundTime),
					ProviderResponse:      sub.rawResponse,
					ProviderNotification:  sub.rawNotification,
					Active:                active,
				}

				if err = subscriptionNotificationCallback(r.Context(), nType, validatedSub, notificationData); err != nil {
					logger.Error("Error invoking Apple IAP subscription notification function", zap.Error(err), zap.String("notification_type", nType.String()), zap.String("notification_payload", string(body)))
					w.WriteHeader(http.StatusOK)
					return
				}
			}

		case "REFUND":
			transactionInfo := notificationData.TransactionInfo
			if transactionInfo == nil {
				logger.Warn("No transaction info available for Apple IAP notification type", zap.String("notification_type", notificationType))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			uid := uuid.Nil
			if transactionInfo.AppAccountToken != "" {
				tokenUID, err := uuid.FromString(transactionInfo.AppAccountToken)
				if err != nil {
					logger.Warn("App Store subscription notification AppAccountToken is an invalid uuid", zap.String("app_account_token", transactionInfo.AppAccountToken), zap.Error(err), zap.String("payload", string(body)))
				} else {
					uid = tokenUID
				}
			}

			env := api.StoreEnvironment_PRODUCTION
			if transactionInfo.Environment == iap.AppleSandboxEnvironment {
				env = api.StoreEnvironment_SANDBOX
			}

			if transactionInfo.ExpiresDate != 0 {
				// This is a subscription related refund.
				if uid.IsNil() {
					s, err := getSubscriptionByOriginalTransactionId(r.Context(), logger, db, nil, transactionInfo.OriginalTransactionId)
					if err != nil {
						logger.Error("Failed to get subscription by original transaction id", zap.Error(err))
						w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
						return
					}
					if s != nil && s.Store != api.StoreProvider_APPLE_APP_STORE {
						logger.Warn("App Store refund notification original transaction ID belongs to another store", zap.String("original_transaction_id", transactionInfo.OriginalTransactionId))
						w.WriteHeader(http.StatusOK)
						return
					}
					if s == nil || s.UserId == "" {
						// No subscription found, we do not want to upsert or run the hook.
						logger.Warn("No userId found for this Apple IAP refund notification", zap.String("notification_type", notificationType), zap.Any("payload", notificationData))
						w.WriteHeader(http.StatusOK)
						return
					}
					uid = uuid.Must(uuid.FromString(s.UserId))
				}

				sub := &storageSubscription{
					userID:                uid,
					originalTransactionId: transactionInfo.OriginalTransactionId,
					store:                 api.StoreProvider_APPLE_APP_STORE,
					productId:             transactionInfo.ProductId,
					purchaseTime:          parseMillisecondUnixTimestamp(transactionInfo.OriginalPurchaseDate),
					environment:           env,
					expireTime:            parseMillisecondUnixTimestamp(transactionInfo.ExpiresDate),
					rawNotification:       string(body),
					refundTime:            parseMillisecondUnixTimestamp(transactionInfo.RevocationDate),
				}

				if err = ExecuteInTx(r.Context(), db, func(tx *sql.Tx) error {
					if err = upsertSubscription(r.Context(), tx, sub); err != nil {
						if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
							logger.Warn("App Store refund notification original transaction ID belongs to another store", zap.String("original_transaction_id", sub.originalTransactionId))
							return ErrSkipNotification
						}
						var pgErr *pgconn.PgError
						if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
							// User id was not found, ignore this notification
							return ErrSkipNotification
						}
						return err
					}
					return nil
				}); err != nil {
					if errors.Is(err, ErrSkipNotification) {
						w.WriteHeader(http.StatusOK)
						return
					}
					logger.Error("Failed to store App Store refund notification subscription data", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}

				// A SEATS subtype refunds only some seats of a multiseat purchase, the transaction has no revocation date
				// and remains valid until all of its seats are revoked.
				if subscriptionNotificationCallback == nil || transactionInfo.RevocationDate == 0 {
					break
				}

				// A refund of an earlier billing cycle leaves the current period untouched, so the stored subscription
				// carries no refund and there's no coherent refunded state to notify.
				if sub.refundTime.Unix() == 0 {
					break
				}

				active := false
				if sub.expireTime.After(time.Now()) && sub.refundTime.Unix() == 0 {
					active = true
				}

				validatedSub := &api.ValidatedSubscription{
					UserId:                uid.String(),
					ProductId:             sub.productId,
					OriginalTransactionId: sub.originalTransactionId,
					Store:                 api.StoreProvider_APPLE_APP_STORE,
					PurchaseTime:          timestamppb.New(sub.purchaseTime),
					CreateTime:            timestamppb.New(sub.createTime),
					UpdateTime:            timestamppb.New(sub.updateTime),
					Environment:           env,
					ExpiryTime:            timestamppb.New(sub.expireTime),
					RefundTime:            timestamppb.New(sub.refundTime),
					ProviderResponse:      sub.rawResponse,
					ProviderNotification:  sub.rawNotification,
					Active:                active,
				}

				if err = subscriptionNotificationCallback(r.Context(), runtime.IAPNotificationRefunded, validatedSub, notificationData); err != nil {
					logger.Error("Error invoking Apple purchase refund runtime function", zap.Error(err))
					w.WriteHeader(http.StatusOK)
					return
				}
			} else {
				// This is a purchase related refund.
				if uid.IsNil() {
					p, err := GetPurchaseByTransactionId(r.Context(), logger, db, nil, transactionInfo.TransactionId)
					if err != nil {
						logger.Error("Failed to get subscription by original transaction id", zap.Error(err))
						w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
						return
					}
					if p == nil || p.UserId == "" {
						// No subscription found, we do not want to upsert or run the hook.
						logger.Warn("No userId found for this Apple IAP refund notification", zap.String("notification_type", notificationType), zap.Any("payload", notificationData))
						w.WriteHeader(http.StatusOK)
						return
					}
					uid = uuid.Must(uuid.FromString(p.UserId))
				}

				purchase := &storagePurchase{
					userID:        uid,
					store:         int(api.StoreProvider_APPLE_APP_STORE),
					productId:     transactionInfo.ProductId,
					transactionId: transactionInfo.TransactionId,
					purchaseTime:  parseMillisecondUnixTimestamp(transactionInfo.PurchaseDate),
					refundTime:    parseMillisecondUnixTimestamp(transactionInfo.RevocationDate),
					environment:   env,
				}

				dbPurchases, err := upsertPurchases(r.Context(), db, purchase)
				if err != nil {
					logger.Error("Failed to store App Store notification purchase data", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if dbPurchases[0].createTime.IsZero() {
					logger.Warn("App Store refund notification transaction ID belongs to another store", zap.String("transaction_id", purchase.transactionId))
					w.WriteHeader(http.StatusOK)
					return
				}

				if purchaseNotificationCallback != nil {
					dbPurchase := dbPurchases[0]
					suid := uid.String()
					// Avoid reporting deleted users as system users.
					if uid.IsNil() {
						suid = ""
					}
					validatedPurchase := &api.ValidatedPurchase{
						UserId:           suid,
						ProductId:        transactionInfo.ProductId,
						TransactionId:    transactionInfo.TransactionId,
						Store:            api.StoreProvider_APPLE_APP_STORE,
						CreateTime:       timestamppb.New(dbPurchase.createTime),
						UpdateTime:       timestamppb.New(dbPurchase.updateTime),
						PurchaseTime:     timestamppb.New(dbPurchase.purchaseTime),
						RefundTime:       timestamppb.New(dbPurchase.refundTime),
						ProviderResponse: string(body),
						Environment:      env,
						SeenBefore:       dbPurchase.seenBefore,
					}

					if err = purchaseNotificationCallback(r.Context(), runtime.IAPNotificationRefunded, validatedPurchase, notificationData); err != nil {
						logger.Error("Error invoking Apple IAP purchase notification function", zap.Error(err), zap.String("notification_type", runtime.IAPNotificationRefunded.String()), zap.String("notification_payload", string(body)))
						w.WriteHeader(http.StatusOK)
						return
					}
				}
			}
		default:
		}
		w.WriteHeader(http.StatusOK)
	}
}

// appleSubscriptionNotificationType maps an App Store notification type and subtype to the notification type reported to the
// runtime subscription notification hook. A zero value means the subscription is stored without invoking the hook.
func appleSubscriptionNotificationType(notificationType, subtype string) runtime.NotificationType {
	switch notificationType {
	case "SUBSCRIBED":
		// INITIAL_BUY or RESUBSCRIBE.
		return runtime.IAPNotificationSubscribed
	case "DID_RENEW", "RENEWAL_EXTENDED":
		// DID_RENEW may have a BILLING_RECOVERY subtype if a previously failed renewal succeeded.
		return runtime.IAPNotificationRenewed
	case "DID_CHANGE_RENEWAL_PREF", "OFFER_REDEEMED":
		switch subtype {
		case "INITIAL_BUY", "RESUBSCRIBE", "UPGRADE":
			// Upgrades take effect immediately.
			return runtime.IAPNotificationSubscribed
		default:
			// DOWNGRADE, or no subtype for a reverted downgrade or an offer applied to an active subscription, take effect at the next renewal.
			return 0
		}
	case "DID_CHANGE_RENEWAL_STATUS":
		if subtype == "AUTO_RENEW_DISABLED" {
			return runtime.IAPNotificationCancelled
		}
		// AUTO_RENEW_ENABLED does not change the subscription entitlement.
		return 0
	case "DID_FAIL_TO_RENEW":
		if subtype == "GRACE_PERIOD" {
			// Access is extended until the grace period expiry date.
			return runtime.IAPNotificationInGracePeriod
		}
		// No grace period, the App Store retries billing while access is suspended.
		return runtime.IAPNotificationOnHold
	case "GRACE_PERIOD_EXPIRED":
		// The App Store keeps retrying billing after the grace period ends.
		return runtime.IAPNotificationOnHold
	case "EXPIRED", "REVOKE":
		// EXPIRED subtypes: VOLUNTARY, BILLING_RETRY, PRICE_INCREASE, PRODUCT_NOT_FOR_SALE.
		return runtime.IAPNotificationExpired
	default:
		return 0
	}
}

func decodeAppleNotificationSignedPayload(appleNotificationSigned *appleNotificationSigned) (*appleNotificationPayload, *runtime.AppleNotificationData, error) {
	if err := iap.ValidateAppleJwsSignature(appleNotificationSigned.SignedPayload); err != nil {
		return nil, nil, fmt.Errorf("failed to validate apple jws header: %s", err.Error())
	}

	tokens := strings.Split(appleNotificationSigned.SignedPayload, ".")
	if len(tokens) < 3 {
		return nil, nil, fmt.Errorf("unexpected apple jws length: %d", len(tokens))
	}

	seg := tokens[1]
	jsonPayload, err := base64.RawStdEncoding.DecodeString(seg)
	if err != nil {
		return nil, nil, err
	}

	var notificationPayload *appleNotificationPayload
	if err = json.Unmarshal(jsonPayload, &notificationPayload); err != nil {
		return nil, nil, err
	}

	var signedTransactionInfo *runtime.AppleNotificationTransactionInfo
	if notificationPayload.Data.SignedTransactionInfo != "" {
		tokens = strings.Split(notificationPayload.Data.SignedTransactionInfo, ".")
		if len(tokens) < 3 {
			return nil, nil, fmt.Errorf("unexpected apple signedTransactionInfo jws length: %d", len(tokens))
		}

		seg = tokens[1]
		jsonPayload, err = base64.RawStdEncoding.DecodeString(seg)
		if err != nil {
			return nil, nil, err
		}

		if err = json.Unmarshal(jsonPayload, &signedTransactionInfo); err != nil {
			return nil, nil, err
		}
	}

	var signedRenewalInfo *runtime.AppleNotificationRenewalInfo
	if notificationPayload.Data.SignedRenewalInfo != "" {
		tokens = strings.Split(notificationPayload.Data.SignedRenewalInfo, ".")
		if len(tokens) < 3 {
			return nil, nil, fmt.Errorf("unexpected apple signedRenewalInfo jws length: %d", len(tokens))
		}

		seg = tokens[1]
		renewalJsonPayload, err := base64.RawStdEncoding.DecodeString(seg)
		if err != nil {
			return nil, nil, err
		}

		if err = json.Unmarshal(renewalJsonPayload, &signedRenewalInfo); err != nil {
			return nil, nil, err
		}
	}

	data := notificationPayload.Data
	data.TransactionInfo = signedTransactionInfo
	data.RenewalInfo = signedRenewalInfo

	return notificationPayload, data, nil
}

type googleStoreNotification struct {
	Message      googleStoreNotificationMessage `json:"message"`
	Subscription string                         `json:"subscription"`
}

type googleStoreNotificationMessage struct {
	Attributes map[string]string `json:"attributes"`
	Data       string            `json:"data"`
	MessageId  string            `json:"messageId"`
}

// googleSubscriptionNotificationType maps a Google Play subscription notification type to the notification type reported
// to the runtime subscription notification hook. A zero value means the subscription is stored without invoking the hook.
func googleSubscriptionNotificationType(googleType runtime.GoogleSubscriptionNotificationType) runtime.NotificationType {
	switch googleType {
	case runtime.GoogleSubscriptionPurchased:
		return runtime.IAPNotificationSubscribed
	case runtime.GoogleSubscriptionRenewed, runtime.GoogleSubscriptionRecovered:
		return runtime.IAPNotificationRenewed
	case runtime.GoogleSubscriptionDeferred:
		// The renewal date was extended by the developer.
		return runtime.IAPNotificationRenewed
	case runtime.GoogleSubscriptionCanceled:
		return runtime.IAPNotificationCancelled
	case runtime.GoogleSubscriptionExpired:
		return runtime.IAPNotificationExpired
	case runtime.GoogleSubscriptionInGracePeriod:
		return runtime.IAPNotificationInGracePeriod
	case runtime.GoogleSubscriptionOnHold, runtime.GoogleSubscriptionPaused:
		return runtime.IAPNotificationOnHold
	case runtime.GoogleSubscriptionRestarted:
		// Auto-renewal was re-enabled, nothing was billed and the entitlement is unchanged, like Apple's AUTO_RENEW_ENABLED.
		return 0
	case runtime.GoogleSubscriptionRevoked:
		// A revocation is always refunded, and Google also sends a voided purchase notification for it, which invokes the
		// Refunded hook. The refund is still stored here so access ends with whichever notification arrives first.
		return 0
	case runtime.GoogleSubscriptionPauseScheduleChanged, runtime.GoogleSubscriptionPriceChangeConfirmed, runtime.GoogleSubscriptionPriceChangeUpdated:
		// These don't change the subscription entitlement or expiry.
		return 0
	default:
		return 0
	}
}

func googleNotificationHandler(logger *zap.Logger, db *sql.DB, config *IAPGoogleConfig, purchaseNotificationCallback RuntimePurchaseNotificationGoogleFunction, subscriptionNotificationCallback RuntimeSubscriptionNotificationGoogleFunction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				logger.Warn("Google Play Billing notification body is too large", zap.Error(err))
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			logger.Error("Failed to decode App Store notification body", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer r.Body.Close()

		var notification *googleStoreNotification
		if err := json.Unmarshal(body, &notification); err != nil {
			logger.With(zap.String("notification_body", string(body))).Error("Failed to unmarshal Google Play Billing notification", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		jsonData, err := base64.URLEncoding.DecodeString(notification.Message.Data)
		if err != nil {
			logger.With(zap.String("notification_body", string(body))).Error("Failed to base64 decode Google Play Billing notification data")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		var googleNotification *runtime.GoogleDeveloperNotificationData
		if err = json.Unmarshal(jsonData, &googleNotification); err != nil {
			logger.With(zap.String("notification_body", string(body))).Error("Failed to json unmarshal Google Play Billing notification payload", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		loggerWithNotification := logger.With(zap.String("notification_payload", string(jsonData)))

		switch {
		case googleNotification.SubscriptionNotification != nil:
			if googleNotification.SubscriptionNotification.NotificationType == runtime.GoogleSubscriptionPendingPurchaseCanceled {
				// A pending purchase was canceled, it never granted anything. Its linked purchase token may point at an
				// active subscription, which must not be overwritten with the canceled purchase.
				loggerWithNotification.Debug("Skipping Google IAP pending purchase canceled notification")
				w.WriteHeader(http.StatusOK)
				return
			}

			gSubscription, _, err := iap.GetSubscriptionV2Google(r.Context(), httpc, config.ClientEmail, config.PrivateKey, googleNotification.PackageName, googleNotification.SubscriptionNotification.PurchaseToken)
			if err != nil {
				if vErr, ok := errors.AsType[*iap.ValidationError](err); ok {
					loggerWithNotification.Error("Error validating Google receipt in notification callback", zap.Error(vErr.Err), zap.Int("status_code", vErr.StatusCode), zap.String("payload", vErr.Payload))
				} else {
					loggerWithNotification.Error("Error validating Google receipt in notification callback", zap.Error(err))
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			loggerWithNotification.Debug("Google IAP subscription notification received", zap.Any("api_response", gSubscription))

			if len(gSubscription.LineItems) == 0 {
				loggerWithNotification.Warn("Google IAP subscription notification has no line items", zap.Any("api_response", gSubscription))
				w.WriteHeader(http.StatusOK)
				return
			}

			uid, err := extractAccountIdentifier(gSubscription)
			if err != nil {
				loggerWithNotification.Error("failed to extract account id", zap.Error(err))
				w.WriteHeader(http.StatusOK)
				return
			}

			transactionId := googleNotification.SubscriptionNotification.PurchaseToken
			if gSubscription.LinkedPurchaseToken != "" {
				transactionId = gSubscription.LinkedPurchaseToken
			}

			if uid == nil {
				s, err := getSubscriptionByOriginalTransactionId(r.Context(), loggerWithNotification, db, nil, transactionId)
				if err != nil {
					loggerWithNotification.Error("Failed to get subscription by original transaction id", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
					return
				}
				if s == nil || s.UserId == "" {
					// No subscription or user found, we do not want to upsert.
					loggerWithNotification.Warn("No userId found for this Google IAP notification", zap.Any("provider_payload", gSubscription))
					w.WriteHeader(http.StatusOK)
					return
				}

				u := uuid.Must(uuid.FromString(s.UserId))
				uid = &u
			}

			env := api.StoreEnvironment_PRODUCTION
			if gSubscription.TestPurchase != nil {
				env = api.StoreEnvironment_SANDBOX
			}

			storageSub := &storageSubscription{
				originalTransactionId: transactionId,
				userID:                *uid,
				store:                 api.StoreProvider_GOOGLE_PLAY_STORE,
				productId:             gSubscription.LineItems[0].ProductId,
				environment:           env,
				expireTime:            gSubscription.LineItems[0].ExpiryTime,
				rawNotification:       string(body),
			}

			// Always store the subscription state returned by Google, the notification type only determines what is reported to the hook.
			notificationType := googleSubscriptionNotificationType(googleNotification.SubscriptionNotification.NotificationType)
			if googleNotification.SubscriptionNotification.NotificationType == runtime.GoogleSubscriptionRevoked {
				storageSub.refundTime = time.Now()
			}

			if err = ExecuteInTx(r.Context(), db, func(tx *sql.Tx) error {
				if err = upsertSubscription(r.Context(), tx, storageSub); err != nil {
					if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
						loggerWithNotification.Warn("Google Play Billing notification original transaction ID belongs to another store", zap.String("original_transaction_id", storageSub.originalTransactionId))
						return ErrSkipNotification
					}
					if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
						// User id was not found, ignore this notification
						return ErrSkipNotification
					}
					return err
				}
				return nil
			}); err != nil {
				if errors.Is(err, ErrSkipNotification) {
					w.WriteHeader(http.StatusOK)
					return
				}
				loggerWithNotification.Error("Failed to store Google Play Billing notification subscription data", zap.Error(err))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			if notificationType != 0 && subscriptionNotificationCallback != nil {
				active := false
				if storageSub.expireTime.After(time.Now()) && storageSub.refundTime.Unix() == 0 {
					active = true
				}

				validatedSub := &api.ValidatedSubscription{
					UserId:                uid.String(),
					ProductId:             storageSub.productId,
					OriginalTransactionId: storageSub.originalTransactionId,
					Store:                 api.StoreProvider_GOOGLE_PLAY_STORE,
					PurchaseTime:          timestamppb.New(storageSub.purchaseTime),
					CreateTime:            timestamppb.New(storageSub.createTime),
					UpdateTime:            timestamppb.New(storageSub.updateTime),
					Environment:           env,
					ExpiryTime:            timestamppb.New(storageSub.expireTime),
					RefundTime:            timestamppb.New(storageSub.refundTime),
					ProviderNotification:  storageSub.rawNotification,
					Active:                active,
				}

				if err := subscriptionNotificationCallback(r.Context(), notificationType, validatedSub, gSubscription); err != nil {
					loggerWithNotification.Error("Error invoking Google IAP subscription notification function", zap.Error(err), zap.String("notification_type", notificationType.String()), zap.Any("google_subscription", gSubscription))
					w.WriteHeader(http.StatusOK)
					return
				}
			}

		case googleNotification.OneTimeProductNotification != nil:
			// We do not handle one time product notifications for now.
		case googleNotification.VoidedPurchaseNotification != nil:
			if googleNotification.VoidedPurchaseNotification.ProductType == runtime.GoogleProductTypeSubscription {
				// This is a subscription related refund/voided notification.
				gSubscription, _, err := iap.GetSubscriptionV2Google(r.Context(), httpc, config.ClientEmail, config.PrivateKey, googleNotification.PackageName, googleNotification.VoidedPurchaseNotification.PurchaseToken)
				if err != nil {
					if vErr, ok := errors.AsType[*iap.ValidationError](err); ok {
						loggerWithNotification.Error("Error validating Google receipt in notification callback", zap.Error(vErr.Err), zap.Int("status_code", vErr.StatusCode), zap.String("payload", vErr.Payload))
					} else {
						loggerWithNotification.Error("Error validating Google receipt in notification callback", zap.Error(err))
					}
					w.WriteHeader(http.StatusInternalServerError)
					return
				}

				loggerWithNotification.Debug("Google IAP subscription notification received", zap.Any("api_response", gSubscription))

				if len(gSubscription.LineItems) == 0 {
					loggerWithNotification.Warn("Google IAP subscription refund notification has no line items", zap.Any("api_response", gSubscription))
					w.WriteHeader(http.StatusOK)
					return
				}

				uid, err := extractAccountIdentifier(gSubscription)
				if err != nil {
					loggerWithNotification.Error("failed to extract account id", zap.Error(err))
					w.WriteHeader(http.StatusOK)
					return
				}

				transactionId := googleNotification.VoidedPurchaseNotification.PurchaseToken
				if gSubscription.LinkedPurchaseToken != "" {
					transactionId = gSubscription.LinkedPurchaseToken
				}

				if uid == nil {
					s, err := getSubscriptionByOriginalTransactionId(r.Context(), loggerWithNotification, db, nil, transactionId)
					if err != nil {
						loggerWithNotification.Error("Failed to get subscription by original transaction id", zap.Error(err))
						w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
						return
					}
					if s == nil || s.UserId == "" {
						// No subscription found, we do not want to upsert.
						loggerWithNotification.Warn("No userId found for this Google IAP refund notification", zap.Any("google_subscription", gSubscription))
						w.WriteHeader(http.StatusOK)
						return
					}

					u := uuid.Must(uuid.FromString(s.UserId))
					uid = &u
				}

				env := api.StoreEnvironment_PRODUCTION
				if gSubscription.TestPurchase != nil {
					env = api.StoreEnvironment_SANDBOX
				}

				storageSub := &storageSubscription{
					originalTransactionId: transactionId,
					userID:                *uid,
					store:                 api.StoreProvider_GOOGLE_PLAY_STORE,
					productId:             gSubscription.LineItems[0].ProductId, // Subscriptions with add-ons have an entry per product in no defined order. Skip handling this for now.
					refundTime:            time.Now(),
					environment:           env,
					expireTime:            gSubscription.LineItems[0].ExpiryTime,
					rawResponse:           "",
					rawNotification:       string(body),
				}

				if err = ExecuteInTx(r.Context(), db, func(tx *sql.Tx) error {
					if err = upsertSubscription(r.Context(), tx, storageSub); err != nil {
						if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
							loggerWithNotification.Warn("Google Play Billing notification original transaction ID belongs to another store", zap.String("original_transaction_id", storageSub.originalTransactionId))
							return ErrSkipNotification
						}
						if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
							// User id was not found, ignore this notification
							return ErrSkipNotification
						}
						return err
					}
					return nil
				}); err != nil {
					if errors.Is(err, ErrSkipNotification) {
						w.WriteHeader(http.StatusOK)
						return
					}
					loggerWithNotification.Error("Failed to store Google Play Billing notification subscription data", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}

				if subscriptionNotificationCallback != nil {
					active := false
					if storageSub.expireTime.After(time.Now()) && storageSub.refundTime.Unix() == 0 {
						active = true
					}

					validatedSub := &api.ValidatedSubscription{
						UserId:                uid.String(),
						ProductId:             storageSub.productId,
						OriginalTransactionId: storageSub.originalTransactionId,
						Store:                 api.StoreProvider_GOOGLE_PLAY_STORE,
						PurchaseTime:          timestamppb.New(storageSub.purchaseTime),
						CreateTime:            timestamppb.New(storageSub.createTime),
						UpdateTime:            timestamppb.New(storageSub.updateTime),
						Environment:           env,
						ExpiryTime:            timestamppb.New(storageSub.expireTime),
						RefundTime:            timestamppb.New(storageSub.refundTime),
						ProviderNotification:  storageSub.rawNotification,
						Active:                active,
					}

					if err := subscriptionNotificationCallback(r.Context(), runtime.IAPNotificationRefunded, validatedSub, gSubscription); err != nil {
						loggerWithNotification.Error("Error invoking Google IAP subscription notification function", zap.Error(err), zap.String("notification_type", runtime.IAPNotificationRefunded.String()), zap.Any("google_subscription", gSubscription))
						w.WriteHeader(http.StatusOK)
						return
					}
				}
			} else {
				// This is a purchase related refund/voided notification.
				gPurchase, err := iap.GetPurchaseV2Google(r.Context(), httpc, config.ClientEmail, config.PrivateKey, googleNotification.PackageName, googleNotification.VoidedPurchaseNotification.PurchaseToken)
				if err != nil {
					if vErr, ok := errors.AsType[*iap.ValidationError](err); ok {
						loggerWithNotification.Error("Error validating Google receipt in notification callback", zap.Error(vErr.Err), zap.Int("status_code", vErr.StatusCode), zap.String("payload", vErr.Payload))
					} else {
						loggerWithNotification.Error("Error validating Google receipt in notification callback", zap.Error(err))
					}
					w.WriteHeader(http.StatusInternalServerError)
					return
				}

				loggerWithNotification.Debug("Google IAP purchase notification received", zap.Any("api_response", gPurchase))

				if len(gPurchase.ProductLineItem) == 0 {
					loggerWithNotification.Warn("Google IAP purchase refund notification has no line items", zap.Any("api_response", gPurchase))
					w.WriteHeader(http.StatusOK)
					return
				}

				uid, err := extractAccountIdentifier(gPurchase)
				if err != nil {
					loggerWithNotification.Error("failed to extract account id", zap.Error(err))
					w.WriteHeader(http.StatusOK)
					return
				}

				transactionId := googleNotification.VoidedPurchaseNotification.PurchaseToken

				if uid == nil {
					s, err := GetPurchaseByTransactionId(r.Context(), loggerWithNotification, db, nil, transactionId)
					if err != nil {
						loggerWithNotification.Error("Failed to get purchase by transaction id", zap.Error(err))
						w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
						return
					}
					if s == nil || s.UserId == "" {
						// No purchase found, we do not want to upsert.
						loggerWithNotification.Warn("No userId found for this Google IAP refund notification", zap.Any("purchase", gPurchase))
						w.WriteHeader(http.StatusOK)
						return
					}

					u := uuid.Must(uuid.FromString(s.UserId))
					uid = &u
				}

				env := api.StoreEnvironment_PRODUCTION
				if gPurchase.TestPurchaseContext != nil {
					env = api.StoreEnvironment_SANDBOX
				}

				sPurchase := &storagePurchase{
					userID:        *uid,
					store:         int(api.StoreProvider_GOOGLE_PLAY_STORE),
					productId:     gPurchase.ProductLineItem[0].ProductId, // Multi-product purchases have an entry per product. Skip handling this for now.
					purchaseTime:  gPurchase.PurchaseCompletionTime,
					transactionId: transactionId,
					refundTime:    time.Now(),
					environment:   env,
				}

				dbPurchases, err := upsertPurchases(r.Context(), db, sPurchase)
				if err != nil {
					if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
						// User id was not found, ignore this notification
						w.WriteHeader(http.StatusOK)
						return
					}
					loggerWithNotification.Error("Failed to store Google Play Billing notification subscription data", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if dbPurchases[0].createTime.IsZero() {
					loggerWithNotification.Warn("Google Play Billing refund notification transaction ID belongs to another store", zap.String("transaction_id", sPurchase.transactionId))
					w.WriteHeader(http.StatusOK)
					return
				}

				if purchaseNotificationCallback != nil {
					suid := uid.String()
					// Avoid reporting deleted users as system users.
					if uid.IsNil() {
						suid = ""
					}
					validatedPurchase := &api.ValidatedPurchase{
						UserId:        suid,
						ProductId:     sPurchase.productId,
						TransactionId: sPurchase.transactionId,
						Store:         api.StoreProvider(sPurchase.store),
						PurchaseTime:  timestamppb.New(sPurchase.purchaseTime),
						CreateTime:    timestamppb.New(sPurchase.createTime),
						UpdateTime:    timestamppb.New(sPurchase.updateTime),
						RefundTime:    timestamppb.New(sPurchase.refundTime),
						Environment:   env,
						SeenBefore:    sPurchase.seenBefore,
					}

					if err := purchaseNotificationCallback(r.Context(), runtime.IAPNotificationRefunded, validatedPurchase, gPurchase); err != nil {
						loggerWithNotification.Error("Error invoking Google IAP purchase notification function", zap.Error(err), zap.String("notification_type", runtime.IAPNotificationRefunded.String()), zap.Any("google_purchase", gPurchase))
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
			}
		}

		w.WriteHeader(http.StatusOK)
	}
}

type ExternalAccountIdentifiersGetter interface {
	GetObfuscatedExternalAccountId() string
	GetObfuscatedExternalProfileId() string
}

func extractAccountIdentifier(data ExternalAccountIdentifiersGetter) (*uuid.UUID, error) {
	var uid *uuid.UUID
	switch {
	case data.GetObfuscatedExternalAccountId() != "":
		extUID, err := uuid.FromString(data.GetObfuscatedExternalAccountId())
		if err != nil {
			return &uuid.UUID{}, err
		}
		uid = &extUID
	case data.GetObfuscatedExternalProfileId() != "":
		extUID, err := uuid.FromString(data.GetObfuscatedExternalProfileId())
		if err != nil {
			return &uuid.UUID{}, err
		}
		uid = &extUID
	default:
		// Not found
		return nil, nil
	}
	return uid, nil
}

func iapProviderNotificationHandler(logger *zap.Logger, db *sql.DB, registry *RuntimeIAPProviderRegistry, provider *RuntimeIAPProviderFunctions, purchaseHook RuntimeIAPPurchaseNotificationFunction, subscriptionHook RuntimeIAPSubscriptionNotificationFunction) http.HandlerFunc {
	logger = logger.With(zap.String("provider", provider.name))
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				logger.Warn("IAP provider notification body is too large", zap.Error(err))
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			logger.Error("Failed to read IAP provider notification body", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		notifications, err := provider.notificationHandler(r.Context(), body, r.Header, r.URL.Query())
		if err != nil {
			logger.Error("Failed to handle IAP provider notification", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		for _, notification := range notifications {
			if notification == nil {
				continue
			}

			if subscription := notification.Subscription; subscription != nil {
				if subscription.OriginalTransactionId == "" {
					logger.Error("IAP provider subscription notification has no original transaction ID")
					continue
				}

				existing, err := getSubscriptionByOriginalTransactionId(r.Context(), logger, db, registry, subscription.OriginalTransactionId)
				if err != nil {
					logger.Error("Failed to get subscription by original transaction id", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
					return
				}
				if existing != nil && existing.Store != api.StoreProvider(provider.storeCode) {
					logger.Warn("IAP provider subscription notification original transaction ID belongs to another store", zap.String("original_transaction_id", subscription.OriginalTransactionId))
					continue
				}

				uid := uuid.FromStringOrNil(notification.UserId)
				if uid.IsNil() {
					if existing == nil || existing.UserId == "" {
						logger.Warn("No userId found for this IAP provider subscription notification", zap.String("original_transaction_id", subscription.OriginalTransactionId))
						continue
					}
					uid = uuid.Must(uuid.FromString(existing.UserId))
				}

				refundTime := subscription.RefundTime
				if refundTime.IsZero() && notification.Type == runtime.IAPNotificationRefunded {
					refundTime = time.Now()
				}
				sub := &storageSubscription{
					userID:                uid,
					originalTransactionId: subscription.OriginalTransactionId,
					store:                 api.StoreProvider(provider.storeCode),
					productId:             subscription.ProductId,
					purchaseTime:          subscription.PurchaseTime,
					environment:           subscription.Environment,
					expireTime:            subscription.ExpiryTime,
					refundTime:            refundTime,
					rawResponse:           subscription.RawResponse,
					rawNotification:       string(body),
				}

				if err = ExecuteInTx(r.Context(), db, func(tx *sql.Tx) error {
					return upsertSubscription(r.Context(), tx, sub)
				}); err != nil {
					if errors.Is(err, errSubscriptionOwnedByAnotherStore) {
						logger.Warn("IAP provider subscription notification original transaction ID belongs to another store", zap.String("original_transaction_id", subscription.OriginalTransactionId))
						continue
					}
					if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
						logger.Warn("User not found for this IAP provider subscription notification", zap.String("original_transaction_id", subscription.OriginalTransactionId))
						continue
					}
					logger.Error("Failed to store IAP provider notification subscription data", zap.Error(err))
					w.WriteHeader(http.StatusInternalServerError)
					return
				}

				if subscriptionHook != nil && notification.Type != 0 {
					suid := sub.userID.String()
					if sub.userID.IsNil() {
						suid = ""
					}
					validatedSub := &api.ValidatedSubscription{
						UserId:                suid,
						ProductId:             sub.productId,
						OriginalTransactionId: sub.originalTransactionId,
						Store:                 sub.store,
						Provider:              provider.name,
						PurchaseTime:          timestamppb.New(sub.purchaseTime),
						CreateTime:            timestamppb.New(sub.createTime),
						UpdateTime:            timestamppb.New(sub.updateTime),
						Environment:           sub.environment,
						ExpiryTime:            timestamppb.New(sub.expireTime),
						RefundTime:            timestamppb.New(sub.refundTime),
						ProviderResponse:      sub.rawResponse,
						ProviderNotification:  sub.rawNotification,
						Active:                sub.Active(),
					}

					if err = subscriptionHook(r.Context(), provider.name, notification.Type, validatedSub, string(body)); err != nil {
						logger.Error("Error invoking IAP provider subscription notification function", zap.Error(err), zap.String("original_transaction_id", sub.originalTransactionId))
					}
				}

				continue
			}

			if notification.Purchase == nil {
				continue
			}
			if notification.Type != runtime.IAPNotificationRefunded {
				logger.Warn("IAP provider purchase notification is not a refund, ignoring", zap.String("notification_type", notification.Type.String()))
				continue
			}
			purchase := notification.Purchase

			existing, err := GetPurchaseByTransactionId(r.Context(), logger, db, registry, purchase.TransactionId)
			if err != nil {
				logger.Error("Failed to get purchase by transaction id", zap.Error(err))
				w.WriteHeader(http.StatusInternalServerError) // Return error to keep retrying.
				return
			}
			if existing != nil && existing.Provider != provider.name {
				logger.Warn("IAP provider refund notification transaction ID belongs to another store", zap.String("transaction_id", purchase.TransactionId))
				continue
			}

			uid := uuid.FromStringOrNil(notification.UserId)
			if uid.IsNil() {
				if existing == nil || existing.UserId == "" {
					logger.Warn("No userId found for this IAP provider refund notification", zap.String("transaction_id", purchase.TransactionId))
					continue
				}
				uid = uuid.Must(uuid.FromString(existing.UserId))
			}

			refundTime := purchase.RefundTime
			if refundTime.IsZero() {
				refundTime = time.Now()
			}
			purchaseToStore := &storagePurchase{
				userID:        uid,
				store:         provider.storeCode,
				productId:     purchase.ProductId,
				transactionId: purchase.TransactionId,
				rawResponse:   purchase.RawResponse,
				purchaseTime:  purchase.PurchaseTime,
				refundTime:    refundTime,
				environment:   purchase.Environment,
			}

			dbPurchases, err := upsertPurchases(r.Context(), db, purchaseToStore)
			if err != nil {
				if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.ForeignKeyViolation && strings.Contains(pgErr.Message, "user_id") {
					logger.Warn("User not found for this IAP provider refund notification", zap.String("transaction_id", purchase.TransactionId))
					continue
				}
				logger.Error("Failed to store IAP provider notification purchase data", zap.Error(err))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if dbPurchases[0].createTime.IsZero() {
				logger.Warn("IAP provider refund notification transaction ID belongs to another store", zap.String("transaction_id", purchase.TransactionId))
				continue
			}

			if purchaseHook != nil {
				dbPurchase := dbPurchases[0]
				suid := uid.String()
				// Avoid reporting deleted users as system users.
				if uid.IsNil() {
					suid = ""
				}
				validatedPurchase := &api.ValidatedPurchase{
					UserId:           suid,
					ProductId:        purchase.ProductId,
					TransactionId:    purchase.TransactionId,
					Store:            api.StoreProvider(provider.storeCode),
					Provider:         provider.name,
					CreateTime:       timestamppb.New(dbPurchase.createTime),
					UpdateTime:       timestamppb.New(dbPurchase.updateTime),
					PurchaseTime:     timestamppb.New(dbPurchase.purchaseTime),
					RefundTime:       timestamppb.New(dbPurchase.refundTime),
					ProviderResponse: purchase.RawResponse,
					Environment:      purchase.Environment,
					SeenBefore:       dbPurchase.seenBefore,
				}

				if err = purchaseHook(r.Context(), provider.name, runtime.IAPNotificationRefunded, validatedPurchase, string(body)); err != nil {
					logger.Error("Error invoking IAP provider notification function", zap.Error(err), zap.String("transaction_id", purchase.TransactionId))
				}
			}

		}

		w.WriteHeader(http.StatusOK)
	}
}
