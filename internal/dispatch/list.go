package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

const (
	apiRoot = "/api/v2/"
	// pageRows is the most rows Dispatch gives a page of a list.
	pageRows = 200
	// maxPages ends a walk whose next never comes to null.
	maxPages = 100
)

var errNoItems = errors.New("the answer holds no list")

// page is one page of a list. Next is nil where the answer has no such
// member, and the JSON null on the last page.
type page[T any] struct {
	Items *[]T            `json:"items"`
	Total *int            `json:"total"`
	Next  json.RawMessage `json:"next"`
}

// ReadList reads a whole list of Dispatch, page after page, each through
// read. path names the first page with its query, without an offset. A page
// names the next one by its address, or else the walk goes on by offset until
// it has the list's total. By offset a row can stand on two pages when others
// come and go meanwhile, so one row of each key is kept. An answer without its
// list, and a list that ends before Dispatch says it does, are errors: neither
// is a short list.
func ReadList[T any](ctx context.Context, path string, key func(*T) string, read func(ctx context.Context, path string, into any) error) ([]T, error) {
	return walk(ctx, path, key, read, false)
}

// ReadListByKey is ReadList for a list in the order of its keys, whose after=
// names the last key read. By offset, a row that leaves moves those behind it,
// and the first of the next page is missed. By key, the page that is not full
// is the last: the total also counts a row that came behind the walk. path has
// no query.
func ReadListByKey[T any](ctx context.Context, path string, key func(*T) string, read func(ctx context.Context, path string, into any) error) ([]T, error) {
	return walk(ctx, path+"?limit="+strconv.Itoa(pageRows), key, read, true)
}

func walk[T any](ctx context.Context, path string, key func(*T) string, read func(ctx context.Context, path string, into any) error, byKey bool) ([]T, error) {
	list, _, hasQuery := strings.Cut(path, "?")
	join := "?"
	if hasQuery {
		join = "&"
	}
	fail := func(format string, args ...any) ([]T, error) {
		return nil, fmt.Errorf("dispatch: %s: "+format, append([]any{list}, args...)...)
	}
	var rows []T
	seen := make(map[string]bool)
	at, offset := path, 0
	for range maxPages {
		var got page[T]
		if err := read(ctx, at, &got); err != nil {
			return nil, err
		}
		if got.Items == nil {
			return fail("%w", errNoItems)
		}
		for _, row := range *got.Items {
			if k := key(&row); !seen[k] {
				seen[k] = true
				rows = append(rows, row)
			}
		}
		offset += len(*got.Items)
		switch {
		case got.Next != nil:
			var next *string
			if err := json.Unmarshal(got.Next, &next); err != nil {
				return fail("the address of the next page is no text")
			}
			if next == nil {
				return rows, nil
			}
			// The address goes after the server's own, so another beginning
			// could send the token to another host.
			if !strings.HasPrefix(*next, apiRoot) {
				return fail("the address of the next page is not under %s", apiRoot)
			}
			at = *next
		case byKey && len(*got.Items) < pageRows:
			return rows, nil
		case byKey:
			at = path + join + "after=" + url.QueryEscape(key(&rows[len(rows)-1]))
		case got.Total == nil:
			return fail("the answer does not say where the list ends")
		case offset >= *got.Total:
			return rows, nil
		case len(*got.Items) == 0:
			return fail("the list ended at row %d of %d", offset, *got.Total)
		default:
			at = path + join + "offset=" + strconv.Itoa(offset)
		}
	}
	return fail("the list has more than %d pages", maxPages)
}

// ReadPeople reads every person in Dispatch through read. Dispatch names a
// person's email login, and has no name for one who never signed in.
func ReadPeople(ctx context.Context, read func(ctx context.Context, path string, into any) error) ([]Person, error) {
	type user struct {
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	users, err := ReadList(ctx, apiRoot+"users?limit="+strconv.Itoa(pageRows), func(u *user) string { return u.Login }, read)
	if err != nil {
		return nil, err
	}
	people := make([]Person, 0, len(users))
	for _, u := range users {
		people = append(people, Person{Name: u.Name, Email: u.Login})
	}
	return people, nil
}

// onePage reads the rows of the one page at path.
func onePage[T any](ctx context.Context, c *Client, route, path string) ([]T, error) {
	var got page[T]
	if err := c.get(ctx, route, path, &got); err != nil {
		return nil, err
	}
	if got.Items == nil {
		return nil, fmt.Errorf("dispatch: %s: %w", route, errNoItems)
	}
	return *got.Items, nil
}

// reader reads pages for route, its errors naming route alone.
func (c *Client) reader(route string) func(context.Context, string, any) error {
	return func(ctx context.Context, path string, into any) error { return c.get(ctx, route, path, into) }
}
