// Copyright 2026 The Flatcar Maintainers
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package lock

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"go.etcd.io/etcd/client/v2"
)

// fakeEtcd serves a single etcd v2 key. If dropNext is set, the next
// compare-and-swap is applied but the connection is closed without a reply.
type fakeEtcd struct {
	mu       sync.Mutex
	value    string
	index    uint64
	dropNext bool
}

func (f *fakeEtcd) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	reply := func(status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Etcd-Index", strconv.FormatUint(f.index, 10))
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
	node := func(action string) string {
		return fmt.Sprintf(`{"action":%q,"node":{"key":%q,"value":%q,"modifiedIndex":%d,"createdIndex":1}}`,
			action, r.URL.Path, f.value, f.index)
	}

	if r.Method == http.MethodGet {
		reply(http.StatusOK, node("get"))
		return
	}

	// PUT: the client sends prevExist and prevIndex as query parameters.
	q := r.URL.Query()
	if q.Get("prevExist") == "false" && f.index != 0 {
		reply(http.StatusPreconditionFailed, `{"errorCode":105,"message":"Key already exists"}`)
		return
	}
	if prev := q.Get("prevIndex"); prev != "" && prev != strconv.FormatUint(f.index, 10) {
		reply(http.StatusPreconditionFailed, `{"errorCode":101,"message":"Compare failed"}`)
		return
	}
	f.value = r.PostFormValue("value")
	f.index++

	if f.dropNext {
		f.dropNext = false
		panic(http.ErrAbortHandler)
	}
	reply(http.StatusOK, node("set"))
}

// A lock request can reach etcd while its response gets lost. The retry has to
// report that the lock is already held by us, because locksmithd relies on
// ErrExist to go ahead with the reboot.
func TestLockRetryAfterLostResponse(t *testing.T) {
	etcd := &fakeEtcd{}
	srv := httptest.NewServer(etcd)
	defer srv.Close()

	newLock := func(id string) *Lock {
		c, err := client.New(client.Config{Endpoints: []string{srv.URL}})
		if err != nil {
			t.Fatal(err)
		}
		elc, err := NewEtcdLockClient(client.NewKeysAPI(c), "")
		if err != nil {
			t.Fatal(err)
		}
		return New(id, elc)
	}
	a, b := newLock("a"), newLock("b")

	etcd.mu.Lock()
	etcd.dropNext = true
	etcd.mu.Unlock()
	if err := a.Lock(); err == nil {
		t.Fatal("Lock should have failed when the response was lost")
	}

	if err := a.Lock(); err != ErrExist {
		t.Errorf("Retry by the holder should return ErrExist, got: %v", err)
	}

	if err := b.Lock(); err == nil || err == ErrExist {
		t.Errorf("Another machine should not get the lock, got: %v", err)
	}

	sem, err := a.Get()
	if err != nil {
		t.Fatal(err)
	}
	if sem.Semaphore != 0 || len(sem.Holders) != 1 || sem.Holders[0] != "a" {
		t.Errorf("Unexpected semaphore: %v", sem)
	}
}
