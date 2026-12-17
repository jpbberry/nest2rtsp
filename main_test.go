package main

import "testing"

func TestEnvPort(t *testing.T) {
	t.Setenv("TEST_PORT", "")
	if got, err := envPort("TEST_PORT", 50000); err != nil || got != 50000 {
		t.Fatalf("envPort with empty value = %d, %v; want 50000, nil", got, err)
	}

	t.Setenv("TEST_PORT", "65535")
	if got, err := envPort("TEST_PORT", 50000); err != nil || got != 65535 {
		t.Fatalf("envPort with maximum value = %d, %v; want 65535, nil", got, err)
	}

	for _, value := range []string{"0", "65536", "abc"} {
		t.Setenv("TEST_PORT", value)
		if _, err := envPort("TEST_PORT", 50000); err == nil {
			t.Errorf("envPort(%q) succeeded; want an error", value)
		}
	}
}

func TestLoadConfigRequiresCredentials(t *testing.T) {
	for _, name := range []string{"CLIENT_ID", "CLIENT_SECRET", "PROJECT_ID", "REFRESH_TOKEN", "DEVICE_ID"} {
		t.Setenv(name, "")
	}
	if _, err := loadConfig(); err == nil {
		t.Fatal("loadConfig succeeded without required credentials")
	}
}

