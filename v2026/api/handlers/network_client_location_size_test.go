package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// What some networks carry from a server on one connection before nothing
// more arrives. The connection stays open, so its client waits.
const locationListConnectionByteCount = 16 * 1024

// A network path that delivers a connection's first
// locationListConnectionByteCount bytes from the server and drops the rest.
type cutOffListener struct {
	net.Listener
	cutOff func()
}

func (self *cutOffListener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &cutOffConn{Conn: conn, remaining: locationListConnectionByteCount, cutOff: self.cutOff}, nil
}

type cutOffConn struct {
	net.Conn
	cutOff func()

	stateLock sync.Mutex
	remaining int
}

func (self *cutOffConn) Write(data []byte) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delivered := data[:min(len(data), self.remaining)]
	self.remaining -= len(delivered)
	if n, err := self.Conn.Write(delivered); err != nil {
		return n, err
	}
	if len(delivered) < len(data) {
		self.cutOff()
	}
	// dropped on the way: the server never learns
	return len(data), nil
}

// The shape of the live list: 92 countries, each with its ids and count.
func testLocationList() *model.FindLocationsResult {
	result := &model.FindLocationsResult{
		Groups:  []*model.LocationGroupResult{},
		Devices: []*model.LocationDeviceResult{},
	}
	for i := range 92 {
		locationId := server.NewId()
		name := fmt.Sprintf("Synthetic country %02d", i)
		result.Locations = append(result.Locations, &model.LocationResult{
			LocationId:        locationId,
			LocationType:      model.LocationTypeCountry,
			Name:              name,
			Country:           name,
			CountryLocationId: &locationId,
			CountryCode:       fmt.Sprintf("%c%c", 'a'+i/26, 'a'+i%26),
			ProviderCount:     97*i + 13,
			Stable:            i%3 != 0,
			StrongPrivacy:     i%4 == 0,
		})
	}
	result.SetStats()
	return result
}

// The list and a search of it reach an ordinary http client, which takes gzip
// as the apps' do, over tls on a path that cuts a connection off after its
// first 16 KB. The plain JSON alone is longer than that.
func TestLocationListsPassAConnectionCutOffAfter16Kb(t *testing.T) {
	list := testLocationList()
	plain, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) <= locationListConnectionByteCount {
		t.Fatalf("the list is %d bytes, want one longer than a connection carries", len(plain))
	}

	for _, test := range []struct {
		name    string
		method  string
		body    string
		handler http.HandlerFunc
	}{
		{"list", http.MethodGet, "", func(w http.ResponseWriter, r *http.Request) {
			serveProviderLocations(func(*session.ClientSession) (*model.FindLocationsResult, error) {
				return list, nil
			}, w, r)
		}},
		{"search", http.MethodPost, `{"query":"synthetic"}`, func(w http.ResponseWriter, r *http.Request) {
			serveFindProviderLocations(func(*model.FindLocationsArgs, *session.ClientSession) (*model.FindLocationsResult, error) {
				return list, nil
			}, w, r)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cutOff := make(chan struct{})
			httpServer := httptest.NewUnstartedServer(test.handler)
			httpServer.Listener = &cutOffListener{
				Listener: httpServer.Listener,
				cutOff:   sync.OnceFunc(func() { close(cutOff) }),
			}
			httpServer.EnableHTTP2 = true
			httpServer.StartTLS()
			// the request ends first, so the server has no one to wait for
			defer httpServer.Close()
			defer cancel()

			type answer struct {
				result *model.FindLocationsResult
				err    error
			}
			answers := make(chan answer, 1)
			go func() {
				result := &model.FindLocationsResult{}
				err := func() error {
					request, err := http.NewRequestWithContext(ctx, test.method, httpServer.URL, strings.NewReader(test.body))
					if err != nil {
						return err
					}
					response, err := httpServer.Client().Do(request)
					if err != nil {
						return err
					}
					defer response.Body.Close()
					body, err := io.ReadAll(response.Body)
					if err != nil {
						return err
					}
					if response.StatusCode != http.StatusOK {
						return fmt.Errorf("status %d: %s", response.StatusCode, body)
					}
					return json.Unmarshal(body, result)
				}()
				answers <- answer{result, err}
			}()

			select {
			case <-cutOff:
				t.Fatalf("the connection was cut off after %d bytes, with the answer of %d not all through",
					locationListConnectionByteCount, len(plain))
			case answer := <-answers:
				if answer.err != nil {
					t.Fatal(answer.err)
				}
				if !reflect.DeepEqual(answer.result, list) {
					t.Fatal("the list changed on the way")
				}
			}
		})
	}
}
