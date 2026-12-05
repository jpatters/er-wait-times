package main

import (
	"errors"
	"reflect"
	"testing"
)

func TestRecordStoresOnlyTheLocationsThatWereFetched(t *testing.T) {
	fetch := func(location string) (*Response, error) {
		if location == "QEH" {
			return nil, errors.New("blocked by the site")
		}
		return &Response{Location: location, TotalPatients: 12}, nil
	}
	var stored []Response
	insert := func(r *Response) error {
		stored = append(stored, *r)
		return nil
	}

	record([]string{"QEH", "PCH"}, fetch, insert)

	want := []Response{{Location: "PCH", TotalPatients: 12}}
	if !reflect.DeepEqual(stored, want) {
		t.Errorf("stored %+v, want %+v", stored, want)
	}
}
