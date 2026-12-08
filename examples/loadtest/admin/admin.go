// Package admin is the data of the load test's admin scenario: people, roles,
// menus and records, all computed from their numbers so that every user, and
// every replica, sees the same ones without a database.
package admin

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// PageSize is the rows of a list page.
const PageSize = 20

var records atomic.Int64

func init() { records.Store(20000) }

// SetRecords sets how many records exist, which the list pages count.
func SetRecords(n int) { records.Store(int64(max(1, n))) }

// Records is how many records exist.
func Records() int { return int(records.Load()) }

func rnd(seed, i uint64) uint64 {
	x := seed*0x9e3779b97f4a7c15 + i*0xbf58476d1ce4e5b9 + 0x94d049bb133111eb
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

var (
	firsts = []string{"Amani", "Baraka", "Chausiku", "Dotto", "Emmanuel", "Fatuma", "Grace", "Hamisi", "Imani", "Juma", "Kabula", "Lulu", "Mussa", "Neema", "Omari", "Pendo", "Rehema", "Salma", "Tumaini", "Upendo", "Vumilia", "Witness", "Yusuf", "Zawadi"}
	lasts  = []string{"Mwakyusa", "Kimaro", "Massawe", "Mushi", "Ngowi", "Swai", "Temba", "Lyimo", "Mrema", "Shirima", "Nnko", "Mollel", "Kessy", "Urassa", "Minja", "Msuya", "Tarimo", "Kileo", "Macha", "Msangi"}
	cos    = []string{"Kilimani Traders", "Serengeti Freight", "Zanzibar Spice", "Tanga Cement", "Mbeya Coffee", "Ruaha Energy", "Kigoma Fisheries", "Arusha Tours", "Dodoma Textiles", "Mtwara Cashew"}
	states = []string{"Pending", "Paid", "Shipped", "Refunded", "Cancelled"}
	acts   = []string{"Order created", "Payment received", "Invoice sent", "Packed", "Handed to courier", "Delivered", "Customer replied", "Note added", "Address changed", "Refund requested"}
)

// Person is a signed-in user.
type Person struct {
	Name, Initials, Email string
	Unread                int
}

// User is user u.
func User(u int) Person {
	r := rnd(1, uint64(u))
	f, l := firsts[r%uint64(len(firsts))], lasts[(r>>8)%uint64(len(lasts))]
	return Person{
		Name:     f + " " + l,
		Initials: f[:1] + l[:1],
		Email:    fmt.Sprintf("%s.%s%d@example.co.tz", strings.ToLower(f), strings.ToLower(l), u),
		Unread:   int((r >> 20) % 9),
	}
}

// Roles are the roles a user can have.
var Roles = []string{"admin", "finance", "support", "viewer"}

// Item is a link of the sidebar.
type Item struct{ Label, Href string }

var menus = map[string][]string{
	"admin":   {"Orders", "Customers", "Invoices", "Reports", "Users", "Audit log", "Settings", "Profile"},
	"finance": {"Orders", "Invoices", "Reports", "Profile"},
	"support": {"Orders", "Customers", "Tickets", "Profile"},
	"viewer":  {"Orders", "Profile"},
}

// Menu is the sidebar a role sees.
func Menu(role string) []Item {
	names, ok := menus[role]
	if !ok {
		names = menus["viewer"]
	}
	out := make([]Item, len(names))
	for i, n := range names {
		href := "/" + strings.ToLower(strings.ReplaceAll(n, " ", "-"))
		if n == "Orders" || n == "Profile" {
			href = "/" + strings.ToLower(n)
		}
		out[i] = Item{n, href}
	}
	return out
}

// Record is an order.
type Record struct {
	ID                               int
	Customer, Email, Company, Status string
	Cents                            int
	Placed                           string
}

// Get is record id.
func Get(id int) Record {
	r := rnd(2, uint64(id))
	f, l := firsts[r%uint64(len(firsts))], lasts[(r>>8)%uint64(len(lasts))]
	return Record{
		ID:       id,
		Customer: f + " " + l,
		Email:    fmt.Sprintf("%s.%s@example.com", strings.ToLower(f), strings.ToLower(l)),
		Company:  cos[(r>>16)%uint64(len(cos))],
		Status:   states[(r>>24)%uint64(len(states))],
		Cents:    int((r>>32)%900000) + 1000,
		Placed:   fmt.Sprintf("2026-%02d-%02d", (r>>48)%12+1, (r>>56)%28+1),
	}
}

// Event is a line of a record's activity.
type Event struct{ At, What, By string }

// Activity is record id's history.
func Activity(id int) []Event {
	r := rnd(3, uint64(id))
	n := 6 + int(r%5)
	out := make([]Event, n)
	for i := range out {
		x := rnd(r, uint64(i))
		out[i] = Event{
			At:   fmt.Sprintf("2026-%02d-%02d %02d:%02d", (x>>8)%12+1, (x>>16)%28+1, (x>>24)%24, (x>>32)%60),
			What: acts[x%uint64(len(acts))],
			By:   User(int((x >> 40) % 400)).Name,
		}
	}
	return out
}

// Sorts are the orders a list can have.
var Sorts = []string{"id", "-id", "customer", "amount", "-amount", "placed"}

// Terms are the searches users run; "" is none.
var Terms = []string{"", "kili", "tanga", "paid", "mwa"}

var order sync.Map

// List is the ids of page p (from 1) of the records matching q, in sort order,
// and how many pages there are.
func List(p int, sort, q string) (ids []int, pages int) {
	key := sort + "\x00" + q
	v, ok := order.Load(key)
	if !ok {
		n := Records()
		all := make([]int, 0, n/2)
		for id := 1; id <= n; id++ {
			if q == "" || rnd(uint64(len(q)), uint64(id)^sig(q))%4 == 0 {
				all = append(all, id)
			}
		}
		if sort != "id" {
			rank := func(id int) uint64 { return rnd(sig(sort), uint64(id)) }
			if sort == "-id" {
				slices.Reverse(all)
			} else {
				slices.SortFunc(all, func(a, b int) int {
					ra, rb := rank(a), rank(b)
					switch {
					case ra < rb:
						return -1
					case ra > rb:
						return 1
					}
					return a - b
				})
			}
		}
		v, _ = order.LoadOrStore(key, all)
	}
	all := v.([]int)
	pages = max(1, (len(all)+PageSize-1)/PageSize)
	p = min(max(1, p), pages)
	return all[(p-1)*PageSize : min(len(all), p*PageSize)], pages
}

func sig(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * 1099511628211
	}
	return h
}

// Store is the service the admin pages read through, as an app's repository
// is: one for the app, injected into a page's mount, which keeps it.
type Store struct{}

// NewStore is the constructor the server registers with web.Provide.
func NewStore() *Store { return &Store{} }

// List is List, through the service.
func (*Store) List(p int, sort, q string) ([]int, int) { return List(p, sort, q) }

// Get is Get, through the service.
func (*Store) Get(id int) Record { return Get(id) }
