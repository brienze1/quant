package process

import "testing"

func TestIncompleteUTF8Tail(t *testing.T) {
	euro := []byte("€")  // 3 bytes
	emoji := []byte("🍺") // 4 bytes
	cases := []struct {
		name string
		data []byte
		want int
	}{
		{"ascii", []byte("hello"), 0},
		{"complete 3-byte", append([]byte("a"), euro...), 0},
		{"complete 4-byte", append([]byte("a"), emoji...), 0},
		{"1 of 3", append([]byte("a"), euro[:1]...), 1},
		{"2 of 3", append([]byte("a"), euro[:2]...), 2},
		{"3 of 4", append([]byte("a"), emoji[:3]...), 3},
		{"stray continuation byte is passed through", []byte{'a', 0x80}, 0},
		{"invalid byte mid-chunk does not hold the chunk back", []byte{'a', 0xff, 'b', 'c'}, 0},
		{"empty", nil, 0},
	}
	for _, tc := range cases {
		if got := incompleteUTF8Tail(tc.data); got != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, got, tc.want)
		}
	}
}
