package redis

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
)

var ctx = context.Background()

func TestHgetAll(t *testing.T) {
	s := miniredis.RunT(t)
	t.Setenv("REDIS_ADDRESS", s.Addr())

	redisClient, _ := NewClient()

	for _, dbName := range []string{"APPL_DB", "COUNTERS_DB", "CONFIG_DB", "STATE_DB"} {
		var expectedResult = map[string]string{"key1": "value1", "key2": "value2"}

		dbId, _ := RedisDbId(dbName)
		for key, value := range expectedResult {
			s.DB(dbId).HSet("hash1", key, value)
		}

		result, err := redisClient.HgetAllFromDb(ctx, dbName, "hash1")
		if err != nil {
			fmt.Println(err)
		}

		if !reflect.DeepEqual(result, expectedResult) {
			t.Errorf("data read is not as expected")
		}
	}
}

func TestHgetFieldFromKeys(t *testing.T) {
	server := miniredis.RunT(t)
	t.Setenv("REDIS_ADDRESS", server.Addr())
	client, err := NewClient()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	db := server.DB(6)
	db.HSet("sensor", "temperature", "12")
	db.HSet("missing-field", "maximum_temperature", "20")
	if err := db.Set("wrong-type", "string"); err != nil {
		t.Fatal(err)
	}
	keys := []string{"missing-key", "sensor", "missing-field"}
	values, err := client.HgetFieldFromKeys(ctx, "STATE_DB", "temperature", keys)
	if err != nil || !reflect.DeepEqual(values, map[string]string{"sensor": "12"}) {
		t.Fatalf("got values %v and error %v", values, err)
	}

	// A missing key earlier in the pipeline must not hide a later real error.
	values, err = client.HgetFieldFromKeys(ctx, "STATE_DB", "temperature", append(keys, "wrong-type"))
	if err == nil || !strings.Contains(err.Error(), "WRONGTYPE") || values != nil {
		t.Fatalf("got values %v and error %v, want no partial values and a WRONGTYPE error", values, err)
	}
}
