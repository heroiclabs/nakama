// Copyright 2026 The Nakama Authors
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
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"google.golang.org/grpc/codes"
)

func TestStorePurchases(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	registry := &RuntimeIAPProviderRegistry{}
	noop := func(context.Context, string, map[string]any, map[string]any) ([]*runtime.IAPProviderPurchase, error, codes.Code) {
		return nil, nil, codes.OK
	}
	if err := registry.Register("custom", "", 1001, noop, nil, nil); err != nil {
		t.Fatal(err)
	}

	userID := uuid.Must(uuid.NewV4())
	InsertUser(t, db, userID)
	purchaseTime := time.Unix(time.Now().Unix()-3600, 0)

	newInput := func() *runtime.PurchaseStoreInput {
		return &runtime.PurchaseStoreInput{
			UserId:        userID.String(),
			TransactionId: GenerateString(),
			ProductId:     "gems_100",
			Store:         api.StoreProvider_GOOGLE_PLAY_STORE,
			PurchaseTime:  purchaseTime,
			Environment:   api.StoreEnvironment_SANDBOX,
		}
	}

	storeOne := func(in *runtime.PurchaseStoreInput) (*api.ValidatedPurchase, error) {
		purchases, err := StorePurchases(ctx, logger, db, registry, []*runtime.PurchaseStoreInput{in})
		if err != nil {
			return nil, err
		}
		if len(purchases) != 1 {
			t.Fatalf("expected 1 purchase, got %d", len(purchases))
		}
		return purchases[0], nil
	}

	t.Run("new purchase", func(t *testing.T) {
		in := newInput()
		p, err := storeOne(in)
		if err != nil {
			t.Fatal(err)
		}
		if p.SeenBefore {
			t.Fatal("expected a new purchase not to be seen before")
		}
		if p.UserId != in.UserId || p.TransactionId != in.TransactionId || p.ProductId != in.ProductId || p.Store != in.Store || p.Environment != in.Environment {
			t.Fatalf("unexpected purchase: %v", p)
		}
		if !p.PurchaseTime.AsTime().Equal(purchaseTime) {
			t.Fatalf("unexpected purchase time: %v", p.PurchaseTime.AsTime())
		}
		if p.CreateTime == nil || p.UpdateTime == nil || p.RefundTime.AsTime().Unix() != 0 {
			t.Fatalf("expected create, update and zero refund times: %v", p)
		}

		stored, err := GetPurchaseByTransactionId(ctx, logger, db, registry, in.TransactionId)
		if err != nil || stored == nil {
			t.Fatalf("expected the purchase to be stored: %v", err)
		}
		if stored.ProviderResponse != "{}" {
			t.Fatalf("unexpected stored provider response: %q", stored.ProviderResponse)
		}
		if stored.ProductId != in.ProductId || stored.Environment != in.Environment {
			t.Fatalf("unexpected stored purchase: %v", stored)
		}
	})

	t.Run("seen before returns the stored purchase", func(t *testing.T) {
		in := newInput()
		if _, err := storeOne(in); err != nil {
			t.Fatal(err)
		}

		again := *in
		again.ProductId = "gems_9999"
		again.RefundTime = time.Unix(time.Now().Unix(), 0)
		p, err := storeOne(&again)
		if err != nil {
			t.Fatal(err)
		}
		if !p.SeenBefore {
			t.Fatal("expected a repeated purchase to be seen before")
		}
		if p.ProductId != in.ProductId {
			t.Fatalf("expected the stored product ID %q, got %q", in.ProductId, p.ProductId)
		}
		if !p.RefundTime.AsTime().Equal(again.RefundTime) {
			t.Fatalf("expected the refund time to be updated, got %v", p.RefundTime.AsTime())
		}
	})

	t.Run("registered provider", func(t *testing.T) {
		in := newInput()
		in.Store = api.StoreProvider(1001)
		p, err := storeOne(in)
		if err != nil {
			t.Fatal(err)
		}
		if p.Provider != "custom" || p.ProviderResponse != "{}" {
			t.Fatalf("unexpected purchase: %v", p)
		}
	})

	t.Run("transaction owned by another store", func(t *testing.T) {
		in := newInput()
		if _, err := storeOne(in); err != nil {
			t.Fatal(err)
		}

		other := *in
		other.Store = api.StoreProvider_APPLE_APP_STORE
		p, err := storeOne(&other)
		if err != nil {
			t.Fatal(err)
		}
		if !p.SeenBefore || p.CreateTime != nil {
			t.Fatalf("expected a seen before purchase that was not stored: %v", p)
		}
		stored, err := GetPurchaseByTransactionId(ctx, logger, db, registry, in.TransactionId)
		if err != nil || stored.Store != in.Store {
			t.Fatalf("expected the original store to keep the purchase: %v %v", stored, err)
		}
	})

	t.Run("invalid input", func(t *testing.T) {
		for name, mutate := range map[string]func(*runtime.PurchaseStoreInput){
			"user ID":        func(in *runtime.PurchaseStoreInput) { in.UserId = "nope" },
			"transaction ID": func(in *runtime.PurchaseStoreInput) { in.TransactionId = "" },
			"product ID":     func(in *runtime.PurchaseStoreInput) { in.ProductId = "" },
			"store":          func(in *runtime.PurchaseStoreInput) { in.Store = api.StoreProvider(1002) },
			"purchase time":  func(in *runtime.PurchaseStoreInput) { in.PurchaseTime = time.Time{} },
			"environment":    func(in *runtime.PurchaseStoreInput) { in.Environment = api.StoreEnvironment(42) },
		} {
			in := newInput()
			mutate(in)
			if _, err := storeOne(in); err == nil {
				t.Errorf("expected invalid %s to be rejected", name)
			}
		}
	})

	t.Run("batch", func(t *testing.T) {
		existing := newInput()
		if _, err := storeOne(existing); err != nil {
			t.Fatal(err)
		}
		otherStore := newInput()
		if _, err := storeOne(otherStore); err != nil {
			t.Fatal(err)
		}

		fresh := newInput()
		again := *existing
		again.ProductId = "gems_9999"
		conflict := *otherStore
		conflict.Store = api.StoreProvider_APPLE_APP_STORE
		custom := newInput()
		custom.Store = api.StoreProvider(1001)

		ins := []*runtime.PurchaseStoreInput{fresh, &again, &conflict, custom}
		purchases, err := StorePurchases(ctx, logger, db, registry, ins)
		if err != nil {
			t.Fatal(err)
		}
		if len(purchases) != len(ins) {
			t.Fatalf("expected %d purchases, got %d", len(ins), len(purchases))
		}
		for i, p := range purchases {
			if p.TransactionId != ins[i].TransactionId {
				t.Fatalf("purchase %d: expected input order, got transaction ID %q", i, p.TransactionId)
			}
		}
		if purchases[0].SeenBefore || purchases[0].CreateTime == nil {
			t.Fatalf("expected a new stored purchase: %v", purchases[0])
		}
		if !purchases[1].SeenBefore || purchases[1].ProductId != existing.ProductId {
			t.Fatalf("expected the existing purchase as stored: %v", purchases[1])
		}
		if !purchases[2].SeenBefore || purchases[2].CreateTime != nil {
			t.Fatalf("expected a seen before purchase that was not stored: %v", purchases[2])
		}
		if purchases[3].SeenBefore || purchases[3].Provider != "custom" {
			t.Fatalf("expected a new purchase for the registered provider: %v", purchases[3])
		}
	})

	t.Run("invalid batch stores nothing", func(t *testing.T) {
		valid := newInput()
		invalid := newInput()
		invalid.ProductId = ""
		if _, err := StorePurchases(ctx, logger, db, registry, []*runtime.PurchaseStoreInput{valid, invalid}); err == nil {
			t.Fatal("expected the batch to be rejected")
		}
		if stored, err := GetPurchaseByTransactionId(ctx, logger, db, registry, valid.TransactionId); err != nil || stored != nil {
			t.Fatalf("expected the valid purchase not to be stored: %v %v", stored, err)
		}
	})

	t.Run("duplicate transaction IDs", func(t *testing.T) {
		in := newInput()
		dup := *in
		if _, err := StorePurchases(ctx, logger, db, registry, []*runtime.PurchaseStoreInput{in, &dup}); err == nil {
			t.Fatal("expected duplicate transaction IDs to be rejected")
		}
	})

	t.Run("empty batch", func(t *testing.T) {
		if _, err := StorePurchases(ctx, logger, db, registry, nil); err == nil {
			t.Fatal("expected an empty batch to be rejected")
		}
	})
}

func TestRuntimePurchasesStore(t *testing.T) {
	db := NewDB(t)
	defer db.Close()
	userID := uuid.Must(uuid.NewV4())
	InsertUser(t, db, userID)

	for _, tc := range []struct {
		name   string
		module string
		source string
	}{
		{"lua", "test", fmt.Sprintf(`
local nk = require("nakama")
local function test(ctx, payload)
	local purchases = {}
	for i, transaction_id in ipairs({payload .. "_1", payload .. "_2"}) do
		purchases[i] = {
			user_id = %q,
			transaction_id = transaction_id,
			product_id = "gems_100",
			store = "GOOGLE_PLAY_STORE",
			purchase_time = 1700000000,
			environment = "SANDBOX",
		}
	end
	return nk.json_encode(nk.purchases_store(purchases))
end
nk.register_rpc(test, "test")`, userID.String())},
		{"javascript", JsEntrypointFilename, fmt.Sprintf(`
function test(ctx, logger, nk, payload) {
	return JSON.stringify(nk.purchasesStore([payload + "_1", payload + "_2"].map(function(transactionId) {
		return {
			userId: %q,
			transactionId: transactionId,
			productId: "gems_100",
			store: "GOOGLE_PLAY_STORE",
			purchaseTime: 1700000000,
			environment: "SANDBOX",
		};
	})));
}
var InitModule = function(ctx, logger, nk, initializer) {
	initializer.registerRpc("test", test);
};`, userID.String())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, _, err := runtimeWithModules(t, map[string]string{tc.module: tc.source})
			if err != nil {
				t.Fatal(err)
			}
			fn := rt.Rpc("test")
			if fn == nil {
				t.Fatal("expected RPC function to be registered")
			}

			transactionID := GenerateString()
			for i, seenBefore := range []bool{false, true} {
				out, err, _ := fn(context.Background(), nil, nil, "", "", "", nil, 0, "", "", "", "", transactionID)
				if err != nil {
					t.Fatal(err)
				}
				var purchases []map[string]any
				if err := json.Unmarshal([]byte(out), &purchases); err != nil {
					t.Fatal(err)
				}
				if len(purchases) != 2 {
					t.Fatalf("call %d: expected 2 purchases, got %d", i, len(purchases))
				}
				seenKey, userKey, timeKey, txKey := "seenBefore", "userId", "purchaseTime", "transactionId"
				if tc.name == "lua" {
					seenKey, userKey, timeKey, txKey = "seen_before", "user_id", "purchase_time", "transaction_id"
				}
				for j, p := range purchases {
					if p[txKey] != fmt.Sprintf("%s_%d", transactionID, j+1) || p[seenKey] != seenBefore || p[userKey] != userID.String() || p["store"] != "GOOGLE_PLAY_STORE" || p["environment"] != "SANDBOX" || p[timeKey] != float64(1700000000) {
						t.Fatalf("call %d: unexpected purchase %d: %v", i, j, p)
					}
				}
			}
		})
	}
}
