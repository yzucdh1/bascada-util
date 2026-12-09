package main

import (
	"encoding/json"
	"os"
	"sort"
)

func obj(v interface{}) map[string]interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		return m
	}
	return nil
}

func arr(v interface{}) []interface{} {
	if a, ok := v.([]interface{}); ok {
		return a
	}
	return nil
}

func getStr(m map[string]interface{}, k string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[k].(string); ok {
		return s
	}
	return ""
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func loadJson(p string) interface{} {
	b, err := os.ReadFile(p)
	if err != nil {
		exitf("读取失败: %s %v", p, err)
	}
	var v interface{}
	if err := json.Unmarshal(b, &v); err != nil {
		exitf("解析失败: %s %v", p, err)
	}
	return v
}
