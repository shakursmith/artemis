package db

import (
	"database/sql"
	"testing"
)

// TestSeedDevData verifies that the seed function creates all expected data.
func TestSeedDevData(t *testing.T) {
	database := setupTestDB(t)

	// Run seed
	err := SeedDevData(database)
	if err != nil {
		t.Fatalf("SeedDevData failed: %v", err)
	}

	// Verify profile was created
	profile, err := GetProfile(database, DevSeedConfig.ProfileID)
	if err != nil {
		t.Fatalf("Expected seeded profile to exist: %v", err)
	}
	if profile.Name != DevSeedConfig.ProfileName {
		t.Errorf("Expected profile name %q, got %q", DevSeedConfig.ProfileName, profile.Name)
	}

	// Verify rooms were created with correct beacon configs
	rooms, err := ListRoomsByProfile(database, DevSeedConfig.ProfileID)
	if err != nil {
		t.Fatalf("Failed to list rooms: %v", err)
	}
	if len(rooms) != len(DevSeedConfig.Rooms) {
		t.Fatalf("Expected %d rooms, got %d", len(DevSeedConfig.Rooms), len(rooms))
	}

	// Build a map of seeded rooms by ID for easy lookup
	seedRoomsByID := make(map[string]seedRoom)
	for _, r := range DevSeedConfig.Rooms {
		seedRoomsByID[r.ID] = r
	}

	for _, room := range rooms {
		expected, ok := seedRoomsByID[room.ID]
		if !ok {
			t.Errorf("Unexpected room ID: %s", room.ID)
			continue
		}
		if room.Name != expected.Name {
			t.Errorf("Room %s: expected name %q, got %q", room.ID, expected.Name, room.Name)
		}
		if room.BeaconUUID == nil || *room.BeaconUUID != expected.BeaconUUID {
			t.Errorf("Room %s: expected beacon UUID %q", room.ID, expected.BeaconUUID)
		}
		if room.BeaconMajor == nil || *room.BeaconMajor != expected.BeaconMajor {
			t.Errorf("Room %s: expected beacon major %d", room.ID, expected.BeaconMajor)
		}
		if room.BeaconMinor == nil || *room.BeaconMinor != expected.BeaconMinor {
			t.Errorf("Room %s: expected beacon minor %d", room.ID, expected.BeaconMinor)
		}
	}

	// Verify devices were created and assigned to correct rooms
	devices, err := ListDevicesByProfile(database, DevSeedConfig.ProfileID)
	if err != nil {
		t.Fatalf("Failed to list devices: %v", err)
	}
	if len(devices) != len(DevSeedConfig.Devices) {
		t.Fatalf("Expected %d devices, got %d", len(DevSeedConfig.Devices), len(devices))
	}

	// Build a map of seeded devices by ID for easy lookup
	seedDevicesByID := make(map[string]seedDevice)
	for _, d := range DevSeedConfig.Devices {
		seedDevicesByID[d.ID] = d
	}

	for _, device := range devices {
		expected, ok := seedDevicesByID[device.ID]
		if !ok {
			t.Errorf("Unexpected device ID: %s", device.ID)
			continue
		}
		if device.Name != expected.Name {
			t.Errorf("Device %s: expected name %q, got %q", device.ID, expected.Name, device.Name)
		}
		if device.DeviceType != expected.DeviceType {
			t.Errorf("Device %s: expected type %q, got %q", device.ID, expected.DeviceType, device.DeviceType)
		}
		if device.RoomID == nil || *device.RoomID != expected.RoomID {
			t.Errorf("Device %s (%s): expected room %q, got %v", device.ID, device.Name, expected.RoomID, device.RoomID)
		}
	}
}

// TestSeedDevDataIdempotent verifies that running seed twice doesn't duplicate data.
func TestSeedDevDataIdempotent(t *testing.T) {
	database := setupTestDB(t)

	// Run seed twice
	if err := SeedDevData(database); err != nil {
		t.Fatalf("First SeedDevData failed: %v", err)
	}
	if err := SeedDevData(database); err != nil {
		t.Fatalf("Second SeedDevData failed: %v", err)
	}

	// Verify only one profile exists
	profiles, err := ListProfiles(database)
	if err != nil {
		t.Fatalf("Failed to list profiles: %v", err)
	}
	if len(profiles) != 1 {
		t.Errorf("Expected 1 profile after double seed, got %d", len(profiles))
	}

	// Verify correct number of rooms (not doubled)
	rooms, err := ListRoomsByProfile(database, DevSeedConfig.ProfileID)
	if err != nil {
		t.Fatalf("Failed to list rooms: %v", err)
	}
	if len(rooms) != len(DevSeedConfig.Rooms) {
		t.Errorf("Expected %d rooms after double seed, got %d", len(DevSeedConfig.Rooms), len(rooms))
	}

	// Verify correct number of devices (not doubled)
	devices, err := ListDevicesByProfile(database, DevSeedConfig.ProfileID)
	if err != nil {
		t.Fatalf("Failed to list devices: %v", err)
	}
	if len(devices) != len(DevSeedConfig.Devices) {
		t.Errorf("Expected %d devices after double seed, got %d", len(DevSeedConfig.Devices), len(devices))
	}
}

// =============================================================================
// Shop Seed Tests
// =============================================================================

// countRows is a helper that returns the number of rows in a table.
func countRows(t *testing.T, database *sql.DB, table string) int {
	t.Helper()
	var count int
	err := database.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count)
	if err != nil {
		t.Fatalf("Failed to count rows in %s: %v", table, err)
	}
	return count
}

// TestSeedShopData verifies that the seed function creates all expected entities:
// business, location, rooms, product menu, categories, items, modifier groups,
// modifiers, loyalty program, customer, and loyalty membership.
func TestSeedShopData(t *testing.T) {
	database := setupTestDB(t)

	// Run the shop seed
	err := SeedShopData(database)
	if err != nil {
		t.Fatalf("SeedShopData failed: %v", err)
	}

	// Get expected counts from the config
	expected := shopSeedEntityCounts()

	// Verify each entity type was created with the expected count
	for table, expectedCount := range expected {
		actual := countRows(t, database, table)
		if actual != expectedCount {
			t.Errorf("Table %s: expected %d rows, got %d", table, expectedCount, actual)
		}
	}

	// Verify the business has the correct name and branding
	biz, err := GetBusiness(database, ShopSeedConfig.BusinessID)
	if err != nil {
		t.Fatalf("Failed to get seeded business: %v", err)
	}
	if biz.Name != ShopSeedConfig.BusinessName {
		t.Errorf("Expected business name %q, got %q", ShopSeedConfig.BusinessName, biz.Name)
	}

	// Verify the location has the correct address
	loc, err := GetLocation(database, ShopSeedConfig.LocationID)
	if err != nil {
		t.Fatalf("Failed to get seeded location: %v", err)
	}
	if loc.Name != ShopSeedConfig.LocationName {
		t.Errorf("Expected location name %q, got %q", ShopSeedConfig.LocationName, loc.Name)
	}

	// Verify rooms belong to the location (not a profile)
	rooms, err := ListRoomsByLocation(database, ShopSeedConfig.LocationID)
	if err != nil {
		t.Fatalf("Failed to list shop rooms: %v", err)
	}
	if len(rooms) != len(ShopSeedConfig.Rooms) {
		t.Errorf("Expected %d shop rooms, got %d", len(ShopSeedConfig.Rooms), len(rooms))
	}
	for _, room := range rooms {
		if room.BeaconUUID == nil || *room.BeaconUUID != ShopSeedConfig.Rooms[0].BeaconUUID {
			t.Errorf("Shop room %s: expected beacon UUID %q", room.Name, ShopSeedConfig.Rooms[0].BeaconUUID)
		}
	}

	// Verify the test customer exists and has the right name
	customer, err := GetCustomer(database, ShopSeedConfig.CustomerID)
	if err != nil {
		t.Fatalf("Failed to get seeded customer: %v", err)
	}
	if customer.FirstName != ShopSeedConfig.CustomerName {
		t.Errorf("Expected customer name %q, got %q", ShopSeedConfig.CustomerName, customer.FirstName)
	}

	// Verify customer sharing settings exist
	sharing, err := GetCustomerSharingSettings(database, ShopSeedConfig.CustomerID)
	if err != nil {
		t.Fatalf("Failed to get customer sharing settings: %v", err)
	}
	if sharing.SharingLevel != ShopSeedConfig.SharingLevel {
		t.Errorf("Expected sharing level %q, got %q", ShopSeedConfig.SharingLevel, sharing.SharingLevel)
	}

	// Verify the loyalty membership has the expected points
	var points int
	err = database.QueryRow(
		"SELECT points_balance FROM loyalty_memberships WHERE customer_id = ? AND business_id = ?",
		ShopSeedConfig.CustomerID, ShopSeedConfig.BusinessID,
	).Scan(&points)
	if err != nil {
		t.Fatalf("Failed to query loyalty membership: %v", err)
	}
	if points != ShopSeedConfig.CustomerPoints {
		t.Errorf("Expected %d loyalty points, got %d", ShopSeedConfig.CustomerPoints, points)
	}
}

// TestSeedShopDataIdempotent verifies that running the shop seed twice
// doesn't duplicate any data — the second run should be a no-op.
func TestSeedShopDataIdempotent(t *testing.T) {
	database := setupTestDB(t)

	// Run seed twice
	if err := SeedShopData(database); err != nil {
		t.Fatalf("First SeedShopData failed: %v", err)
	}
	if err := SeedShopData(database); err != nil {
		t.Fatalf("Second SeedShopData failed: %v", err)
	}

	// Verify counts haven't doubled
	expected := shopSeedEntityCounts()
	for table, expectedCount := range expected {
		actual := countRows(t, database, table)
		if actual != expectedCount {
			t.Errorf("Table %s after double seed: expected %d rows, got %d", table, expectedCount, actual)
		}
	}
}

// TestSeedBothDevAndShop verifies that the dev seed and shop seed can
// coexist in the same database without conflicts. They use different
// UUID spaces so there should be no collisions.
func TestSeedBothDevAndShop(t *testing.T) {
	database := setupTestDB(t)

	// Seed both
	if err := SeedDevData(database); err != nil {
		t.Fatalf("SeedDevData failed: %v", err)
	}
	if err := SeedShopData(database); err != nil {
		t.Fatalf("SeedShopData failed: %v", err)
	}

	// Dev seed creates 1 profile, 3 rooms (belonging to profile), 10 devices
	profiles, err := ListProfiles(database)
	if err != nil {
		t.Fatalf("Failed to list profiles: %v", err)
	}
	if len(profiles) != 1 {
		t.Errorf("Expected 1 profile, got %d", len(profiles))
	}

	devRooms, err := ListRoomsByProfile(database, DevSeedConfig.ProfileID)
	if err != nil {
		t.Fatalf("Failed to list dev rooms: %v", err)
	}
	if len(devRooms) != len(DevSeedConfig.Rooms) {
		t.Errorf("Expected %d dev rooms, got %d", len(DevSeedConfig.Rooms), len(devRooms))
	}

	// Shop seed creates 1 business, 1 location, 2 rooms (belonging to location)
	shopRooms, err := ListRoomsByLocation(database, ShopSeedConfig.LocationID)
	if err != nil {
		t.Fatalf("Failed to list shop rooms: %v", err)
	}
	if len(shopRooms) != len(ShopSeedConfig.Rooms) {
		t.Errorf("Expected %d shop rooms, got %d", len(ShopSeedConfig.Rooms), len(shopRooms))
	}

	// Total rooms = dev rooms + shop rooms (they're in the same table but
	// associated differently: dev rooms via profile_id, shop rooms via location_id)
	var totalRooms int
	err = database.QueryRow("SELECT COUNT(*) FROM rooms").Scan(&totalRooms)
	if err != nil {
		t.Fatalf("Failed to count total rooms: %v", err)
	}
	expectedTotal := len(DevSeedConfig.Rooms) + len(ShopSeedConfig.Rooms)
	if totalRooms != expectedTotal {
		t.Errorf("Expected %d total rooms, got %d", expectedTotal, totalRooms)
	}

	// Verify business exists alongside profile
	biz, err := GetBusiness(database, ShopSeedConfig.BusinessID)
	if err != nil {
		t.Fatalf("Failed to get business after both seeds: %v", err)
	}
	if biz.Name != ShopSeedConfig.BusinessName {
		t.Errorf("Expected business name %q, got %q", ShopSeedConfig.BusinessName, biz.Name)
	}
}
