package db

import (
	"database/sql"
	"fmt"
	"log"
	"time"
)

// seedDevice holds the config for a device to be seeded into the database.
type seedDevice struct {
	ID         string
	Name       string
	DeviceType string
	RoomID     string // which room this device belongs to
}

// seedRoom holds the config for a room to be seeded, including its beacon config.
type seedRoom struct {
	ID          string
	Name        string
	Icon        string
	BeaconUUID  string
	BeaconMajor int
	BeaconMinor int
}

// DevSeedConfig defines the complete local development configuration.
// This captures Shakur's home setup so it can be recreated instantly
// after a fresh build instead of manually re-adding everything through the app.
//
// To update: just edit the structs below and restart with SEED_DEV_DATA=true.
var DevSeedConfig = struct {
	ProfileID   string
	ProfileName string
	Rooms       []seedRoom
	Devices     []seedDevice
}{
	// Fixed profile ID so the iOS app can store/reuse it across rebuilds
	ProfileID:   "f3417317-30ca-46b0-9ec4-19dc4d90509f",
	ProfileName: "Shakur",

	Rooms: []seedRoom{
		{
			ID:          "c377df21-5a7e-410d-b744-2488f686cd14",
			Name:        "Office",
			Icon:        "desktopcomputer",
			BeaconUUID:  "00000000-0000-0000-0000-000000000000",
			BeaconMajor: 1,
			BeaconMinor: 1,
		},
		{
			ID:          "11d48650-196a-494c-bb0b-932bf46c9373",
			Name:        "Bedroom",
			Icon:        "bed.double",
			BeaconUUID:  "00000000-0000-0000-0000-000000000000",
			BeaconMajor: 1,
			BeaconMinor: 2,
		},
		{
			ID:          "a6341cd0-72a5-494e-80e6-abe735ea40ef",
			Name:        "Living Room",
			Icon:        "sofa",
			BeaconUUID:  "00000000-0000-0000-0000-000000000000",
			BeaconMajor: 1,
			BeaconMinor: 3,
		},
	},

	Devices: []seedDevice{
		// Office devices
		{ID: "ff342a65-411e-4cc0-9c3f-b4aa12d3a2dc", Name: "Shakur's Desk", DeviceType: "govee_light", RoomID: "c377df21-5a7e-410d-b744-2488f686cd14"},
		{ID: "e56f0365-af78-4b02-9f80-ad3a73987463", Name: "SHAKUR's desk lamp", DeviceType: "govee_light", RoomID: "c377df21-5a7e-410d-b744-2488f686cd14"},
		{ID: "636618e1-0a19-470e-b22d-7645853cffc9", Name: "office lamp - bottom", DeviceType: "govee_light", RoomID: "c377df21-5a7e-410d-b744-2488f686cd14"},
		{ID: "d2069915-b2e2-4737-92bd-f569ed3ade55", Name: "office lamp - top", DeviceType: "govee_light", RoomID: "c377df21-5a7e-410d-b744-2488f686cd14"},
		{ID: "7ae7296b-988b-49e4-a67b-05da2a549ced", Name: "Najah Desk Light", DeviceType: "govee_light", RoomID: "c377df21-5a7e-410d-b744-2488f686cd14"},

		// Bedroom devices
		{ID: "5a5e6268-d5c8-4aa9-bef3-141d1e3639d3", Name: "Bedroom TV", DeviceType: "govee_light", RoomID: "11d48650-196a-494c-bb0b-932bf46c9373"},
		{ID: "060374e1-0de5-467d-b058-b06e6f8878f4", Name: "bedroom lamp 1/2", DeviceType: "govee_light", RoomID: "11d48650-196a-494c-bb0b-932bf46c9373"},
		{ID: "0809e05c-2f18-4667-a831-256cafd4665e", Name: "bedroom lamp 2/2", DeviceType: "govee_light", RoomID: "11d48650-196a-494c-bb0b-932bf46c9373"},

		// Living Room devices
		{ID: "6a5e5438-6c3d-41b0-ad54-b249d3a8a67c", Name: "living room ramp", DeviceType: "govee_light", RoomID: "a6341cd0-72a5-494e-80e6-abe735ea40ef"},
	},
}

// SeedDevData populates the database with the local development configuration.
// This is idempotent — if the profile already exists, it skips seeding entirely.
// Call this on startup when SEED_DEV_DATA=true to avoid manually re-creating
// your profile, rooms, devices, and beacon configs after every rebuild.
func SeedDevData(database *sql.DB) error {
	cfg := DevSeedConfig

	// Check if the dev profile already exists — if so, skip seeding
	var exists int
	err := database.QueryRow("SELECT COUNT(*) FROM profiles WHERE id = ?", cfg.ProfileID).Scan(&exists)
	if err != nil {
		return fmt.Errorf("failed to check for existing seed data: %w", err)
	}
	if exists > 0 {
		log.Printf("🌱 Dev seed data already present (profile %s exists), skipping", cfg.ProfileID)
		return nil
	}

	// Use a transaction so everything succeeds or nothing does
	tx, err := database.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin seed transaction: %w", err)
	}
	defer tx.Rollback() // no-op if committed

	now := time.Now().UTC()

	// 1. Create the profile
	_, err = tx.Exec(
		"INSERT INTO profiles (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)",
		cfg.ProfileID, cfg.ProfileName, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed profile: %w", err)
	}
	log.Printf("🌱 Seeded profile: %s (%s)", cfg.ProfileName, cfg.ProfileID)

	// 2. Create rooms with beacon configs
	for _, room := range cfg.Rooms {
		_, err = tx.Exec(
			"INSERT INTO rooms (id, profile_id, name, icon, beacon_uuid, beacon_major, beacon_minor, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			room.ID, cfg.ProfileID, room.Name, room.Icon,
			room.BeaconUUID, room.BeaconMajor, room.BeaconMinor,
			now, now,
		)
		if err != nil {
			return fmt.Errorf("failed to seed room %s: %w", room.Name, err)
		}
		log.Printf("🌱 Seeded room: %s (beacon minor=%d)", room.Name, room.BeaconMinor)
	}

	// 3. Create devices and assign them to rooms
	for _, device := range cfg.Devices {
		_, err = tx.Exec(
			"INSERT INTO devices (id, profile_id, room_id, name, device_type, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
			device.ID, cfg.ProfileID, device.RoomID, device.Name, device.DeviceType,
			now, now,
		)
		if err != nil {
			return fmt.Errorf("failed to seed device %s: %w", device.Name, err)
		}
	}
	log.Printf("🌱 Seeded %d devices across %d rooms", len(cfg.Devices), len(cfg.Rooms))

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit seed transaction: %w", err)
	}

	log.Printf("🌱 Dev seed data loaded successfully!")
	return nil
}

// =============================================================================
// Shop Seed Data — a realistic coffee shop for testing shop mode end-to-end.
// =============================================================================

// shopSeedCategory holds a product menu category and its items.
type shopSeedCategory struct {
	ID    string
	Name  string
	Desc  string
	Order int
	Items []shopSeedItem
}

// shopSeedItem holds a menu item within a category.
type shopSeedItem struct {
	ID             string
	Name           string
	Desc           string
	PriceMinor     int    // cents
	Order          int
	DietaryTags    string // JSON array string, e.g. `["vegan"]`
	PrepMinutes    int    // prep time in minutes (MO-010); 0 = column default (15)
	ModifierGroups []shopSeedModifierGroup
}

// shopSeedModifierGroup holds a modifier group attached to an item.
type shopSeedModifierGroup struct {
	ID   string
	Name string
	Min  int
	Max  int
	Order int
	Modifiers []shopSeedModifier
}

// shopSeedModifier holds a single modifier option within a group.
type shopSeedModifier struct {
	ID         string
	Name       string
	PriceAdj   int  // cents adjustment (can be 0 or positive)
	IsDefault  bool
	Order      int
}

// shopSeedRoom holds a room belonging to the shop location.
type shopSeedRoom struct {
	ID          string
	Name        string
	Icon        string
	BeaconUUID  string
	BeaconMajor int
	BeaconMinor int
}

// ShopSeedConfig defines the complete coffee shop seed data.
// All UUIDs are fixed so references are stable across rebuilds.
// The "b" prefix in IDs stands for "business-seed" to avoid collisions
// with the dev seed (which uses randomly-generated UUIDs).
var ShopSeedConfig = struct {
	// Business
	BusinessID    string
	BusinessName  string
	BusinessDesc  string
	AccentColor   string
	FeaturesJSON  string
	ExtrasJSON    string

	// Location
	LocationID    string
	LocationName  string
	Street        string
	City          string
	State         string
	PostalCode    string
	Country       string
	Timezone      string
	OpeningHours  string // JSON
	OrderModes    string // JSON

	// Location tax settings (MO-018), in milli-percent (9.5% = 9500).
	// TaxRateMilliPercent applies to prepared food; GroceryTaxRateMilliPercent
	// to grocery items (0 = groceries untaxed, as in most US states).
	TaxRateMilliPercent        int
	GroceryTaxRateMilliPercent int

	// Rooms
	Rooms []shopSeedRoom

	// Product Menu
	MenuID   string
	MenuName string
	MenuDesc string
	Categories []shopSeedCategory

	// Loyalty Program
	LoyaltyID          string
	LoyaltyName        string
	PointsMultiplier   float64
	RewardThreshold    int
	RewardDescription  string

	// Test Customer
	CustomerID         string
	CustomerName       string
	CustomerPoints     int
	SharingLevel       string
}{
	// === Business ===
	BusinessID:   "b0000000-0000-0000-0000-000000000001",
	BusinessName: "Sunrise Coffee Co.",
	BusinessDesc: "Portland's favorite neighborhood coffee shop — locally roasted beans, fresh pastries, and good vibes.",
	AccentColor:  "#D4A574",
	FeaturesJSON: `{"menuEnabled":true,"rewardsEnabled":true,"reviewsEnabled":true,"cartEnabled":true}`,
	ExtrasJSON:   `[{"type":"wifi","label":"Free WiFi"},{"type":"parking","label":"Street Parking"}]`,

	// === Location ===
	LocationID:   "l0000000-0000-0000-0000-000000000001",
	LocationName: "Downtown",
	Street:       "742 NW Everett St",
	City:         "Portland",
	State:        "OR",
	PostalCode:   "97209",
	Country:      "US",
	Timezone:     "America/Los_Angeles",
	// Opening hours: Mon-Fri 6am-6pm, Sat-Sun 7am-5pm.
	// Uses the OpeningHours schema ({"ranges":[...]} per day). The previous
	// flat {"open","close"} shape didn't decode into DayHours, so the seed shop
	// always read as closed — which would also make every pickup estimate
	// "closed" (MO-010).
	OpeningHours: `{"monday":{"ranges":[{"open":"06:00","close":"18:00"}]},"tuesday":{"ranges":[{"open":"06:00","close":"18:00"}]},"wednesday":{"ranges":[{"open":"06:00","close":"18:00"}]},"thursday":{"ranges":[{"open":"06:00","close":"18:00"}]},"friday":{"ranges":[{"open":"06:00","close":"18:00"}]},"saturday":{"ranges":[{"open":"07:00","close":"17:00"}]},"sunday":{"ranges":[{"open":"07:00","close":"17:00"}]}}`,
	OrderModes:   `["pickup","dineIn"]`,

	// A typical combined US café rate (state + county + city), groceries
	// untaxed. Note: Oregon really has no sales tax; 9.5% is used here so the
	// seed shop reproduces the contract's worked example (2 lattes + beans →
	// $1.00 tax) for manual validation. Change it via PUT tax-settings.
	TaxRateMilliPercent:        9500,
	GroceryTaxRateMilliPercent: 0,

	// === Rooms ===
	Rooms: []shopSeedRoom{
		{
			ID:          "r0000000-0000-0000-0000-000000000001",
			Name:        "Main Floor",
			Icon:        "cup.and.saucer",
			BeaconUUID:  "11111111-1111-1111-1111-111111111111",
			BeaconMajor: 2,
			BeaconMinor: 1,
		},
		{
			ID:          "r0000000-0000-0000-0000-000000000002",
			Name:        "Patio",
			Icon:        "sun.max",
			BeaconUUID:  "11111111-1111-1111-1111-111111111111",
			BeaconMajor: 2,
			BeaconMinor: 2,
		},
	},

	// === Product Menu ===
	MenuID:   "m0000000-0000-0000-0000-000000000001",
	MenuName: "All Day Menu",
	MenuDesc: "Our full menu available all day long",

	Categories: []shopSeedCategory{
		// --- Coffee & Espresso ---
		{
			ID: "c0000000-0000-0000-0000-000000000001", Name: "Coffee & Espresso",
			Desc: "Freshly brewed and hand-crafted espresso drinks", Order: 0,
			Items: []shopSeedItem{
				{
					ID: "i0000000-0000-0000-0000-000000000001", Name: "House Drip Coffee",
					Desc: "Our signature medium roast, brewed fresh every hour", PriceMinor: 325, Order: 0, PrepMinutes: 3,
					ModifierGroups: []shopSeedModifierGroup{
						{
							ID: "mg000000-0000-0000-0000-000000000001", Name: "Size", Min: 1, Max: 1, Order: 0,
							Modifiers: []shopSeedModifier{
								{ID: "md000000-0000-0000-0000-000000000001", Name: "Small (12oz)", PriceAdj: 0, IsDefault: true, Order: 0},
								{ID: "md000000-0000-0000-0000-000000000002", Name: "Medium (16oz)", PriceAdj: 75, IsDefault: false, Order: 1},
								{ID: "md000000-0000-0000-0000-000000000003", Name: "Large (20oz)", PriceAdj: 150, IsDefault: false, Order: 2},
							},
						},
					},
				},
				{
					ID: "i0000000-0000-0000-0000-000000000002", Name: "Vanilla Latte",
					Desc: "Espresso with steamed milk and house-made vanilla syrup", PriceMinor: 550, Order: 1, PrepMinutes: 5,
					ModifierGroups: []shopSeedModifierGroup{
						{
							ID: "mg000000-0000-0000-0000-000000000002", Name: "Size", Min: 1, Max: 1, Order: 0,
							Modifiers: []shopSeedModifier{
								{ID: "md000000-0000-0000-0000-000000000004", Name: "Small (12oz)", PriceAdj: 0, IsDefault: true, Order: 0},
								{ID: "md000000-0000-0000-0000-000000000005", Name: "Medium (16oz)", PriceAdj: 75, IsDefault: false, Order: 1},
								{ID: "md000000-0000-0000-0000-000000000006", Name: "Large (20oz)", PriceAdj: 150, IsDefault: false, Order: 2},
							},
						},
						{
							ID: "mg000000-0000-0000-0000-000000000003", Name: "Milk Options", Min: 1, Max: 1, Order: 1,
							Modifiers: []shopSeedModifier{
								{ID: "md000000-0000-0000-0000-000000000007", Name: "Whole Milk", PriceAdj: 0, IsDefault: true, Order: 0},
								{ID: "md000000-0000-0000-0000-000000000008", Name: "Oat Milk", PriceAdj: 75, IsDefault: false, Order: 1},
								{ID: "md000000-0000-0000-0000-000000000009", Name: "Almond Milk", PriceAdj: 75, IsDefault: false, Order: 2},
							},
						},
					},
				},
				{
					ID: "i0000000-0000-0000-0000-000000000003", Name: "Cold Brew",
					Desc: "Slow-steeped for 20 hours, smooth and bold", PriceMinor: 475, Order: 2, PrepMinutes: 2,
					ModifierGroups: []shopSeedModifierGroup{
						{
							ID: "mg000000-0000-0000-0000-000000000004", Name: "Size", Min: 1, Max: 1, Order: 0,
							Modifiers: []shopSeedModifier{
								{ID: "md000000-0000-0000-0000-000000000010", Name: "Small (12oz)", PriceAdj: 0, IsDefault: true, Order: 0},
								{ID: "md000000-0000-0000-0000-000000000011", Name: "Medium (16oz)", PriceAdj: 75, IsDefault: false, Order: 1},
								{ID: "md000000-0000-0000-0000-000000000012", Name: "Large (20oz)", PriceAdj: 150, IsDefault: false, Order: 2},
							},
						},
					},
				},
				{
					ID: "i0000000-0000-0000-0000-000000000004", Name: "Espresso",
					Desc: "Double shot of our house espresso blend", PriceMinor: 350, Order: 3, PrepMinutes: 3,
				},
			},
		},

		// --- Pastries ---
		{
			ID: "c0000000-0000-0000-0000-000000000002", Name: "Pastries",
			Desc: "Baked fresh daily at our partner bakery", Order: 1,
			Items: []shopSeedItem{
				{
					ID: "i0000000-0000-0000-0000-000000000005", Name: "Butter Croissant",
					Desc: "Flaky, golden, made with real French butter", PriceMinor: 395, Order: 0, PrepMinutes: 2,
				},
				{
					ID: "i0000000-0000-0000-0000-000000000006", Name: "Blueberry Muffin",
					Desc: "Loaded with fresh Oregon blueberries", PriceMinor: 425, Order: 1, PrepMinutes: 1,
					DietaryTags: `["vegetarian"]`,
				},
				{
					ID: "i0000000-0000-0000-0000-000000000007", Name: "Cinnamon Roll",
					Desc: "Warm, gooey, topped with cream cheese icing", PriceMinor: 495, Order: 2, PrepMinutes: 4,
					DietaryTags: `["vegetarian"]`,
				},
			},
		},

		// --- Sandwiches ---
		{
			ID: "c0000000-0000-0000-0000-000000000003", Name: "Sandwiches",
			Desc: "Made to order with locally sourced ingredients", Order: 2,
			Items: []shopSeedItem{
				{
					ID: "i0000000-0000-0000-0000-000000000008", Name: "Turkey Avocado Club",
					Desc: "Roasted turkey, avocado, bacon, lettuce, tomato on sourdough", PriceMinor: 1195, Order: 0, PrepMinutes: 12,
					ModifierGroups: []shopSeedModifierGroup{
						{
							ID: "mg000000-0000-0000-0000-000000000005", Name: "Add-ons", Min: 0, Max: 3, Order: 0,
							Modifiers: []shopSeedModifier{
								{ID: "md000000-0000-0000-0000-000000000013", Name: "Extra Avocado", PriceAdj: 200, IsDefault: false, Order: 0},
								{ID: "md000000-0000-0000-0000-000000000014", Name: "Extra Bacon", PriceAdj: 250, IsDefault: false, Order: 1},
								{ID: "md000000-0000-0000-0000-000000000015", Name: "Side of Chips", PriceAdj: 150, IsDefault: false, Order: 2},
							},
						},
					},
				},
				{
					ID: "i0000000-0000-0000-0000-000000000009", Name: "Caprese Panini",
					Desc: "Fresh mozzarella, tomato, basil, balsamic glaze on ciabatta", PriceMinor: 1095, Order: 1, PrepMinutes: 12,
					DietaryTags: `["vegetarian"]`,
					ModifierGroups: []shopSeedModifierGroup{
						{
							ID: "mg000000-0000-0000-0000-000000000006", Name: "Add-ons", Min: 0, Max: 3, Order: 0,
							Modifiers: []shopSeedModifier{
								{ID: "md000000-0000-0000-0000-000000000016", Name: "Extra Avocado", PriceAdj: 200, IsDefault: false, Order: 0},
								{ID: "md000000-0000-0000-0000-000000000017", Name: "Side of Chips", PriceAdj: 150, IsDefault: false, Order: 1},
							},
						},
					},
				},
			},
		},
	},

	// === Loyalty Program ===
	LoyaltyID:         "lp000000-0000-0000-0000-000000000001",
	LoyaltyName:       "Sunrise Rewards",
	PointsMultiplier:  1.0,
	RewardThreshold:   100,
	RewardDescription: "Free coffee of your choice (any size)",

	// === Test Customer ===
	CustomerID:     "cu000000-0000-0000-0000-000000000001",
	CustomerName:   "Alex",
	CustomerPoints: 42,
	SharingLevel:   "standard",
}

// SeedShopData populates the database with a realistic coffee shop for testing.
// This is idempotent — if the business already exists, it skips seeding entirely.
// Call this on startup when SEED_SHOP_DATA=true to get a fully-populated shop
// for end-to-end testing of shop mode (menu, loyalty, ordering, etc.).
func SeedShopData(database *sql.DB) error {
	cfg := ShopSeedConfig

	// Check if the shop business already exists — if so, skip seeding
	var exists int
	err := database.QueryRow("SELECT COUNT(*) FROM businesses WHERE id = ?", cfg.BusinessID).Scan(&exists)
	if err != nil {
		return fmt.Errorf("failed to check for existing shop seed data: %w", err)
	}
	if exists > 0 {
		log.Printf("🏪 Shop seed data already present (business %s exists), skipping", cfg.BusinessID)
		return nil
	}

	// Use a transaction so everything succeeds or nothing does
	tx, err := database.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin shop seed transaction: %w", err)
	}
	defer tx.Rollback() // no-op if committed

	now := time.Now().UTC()

	// 1. Create the business with branding and feature flags
	_, err = tx.Exec(
		`INSERT INTO businesses (id, name, description, accent_color, features_json, extras_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		cfg.BusinessID, cfg.BusinessName, cfg.BusinessDesc, cfg.AccentColor,
		cfg.FeaturesJSON, cfg.ExtrasJSON, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed business: %w", err)
	}
	log.Printf("🏪 Seeded business: %s", cfg.BusinessName)

	// 2. Create the location with structured address, timezone, and hours
	_, err = tx.Exec(
		`INSERT INTO locations (id, business_id, name, street, city, state, postal_code, country, timezone, opening_hours, order_modes_json,
		                        tax_rate_milli_percent, grocery_tax_rate_milli_percent, tax_settings_updated_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cfg.LocationID, cfg.BusinessID, cfg.LocationName,
		cfg.Street, cfg.City, cfg.State, cfg.PostalCode, cfg.Country,
		cfg.Timezone, cfg.OpeningHours, cfg.OrderModes,
		cfg.TaxRateMilliPercent, cfg.GroceryTaxRateMilliPercent, now, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed location: %w", err)
	}
	log.Printf("🏪 Seeded location: %s (%s, %s)", cfg.LocationName, cfg.City, cfg.State)

	// 3. Create rooms with beacon configs (belonging to the location, not a profile)
	for _, room := range cfg.Rooms {
		_, err = tx.Exec(
			`INSERT INTO rooms (id, location_id, name, icon, beacon_uuid, beacon_major, beacon_minor, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			room.ID, cfg.LocationID, room.Name, room.Icon,
			room.BeaconUUID, room.BeaconMajor, room.BeaconMinor, now, now,
		)
		if err != nil {
			return fmt.Errorf("failed to seed shop room %s: %w", room.Name, err)
		}
		log.Printf("🏪 Seeded room: %s (beacon major=%d, minor=%d)", room.Name, room.BeaconMajor, room.BeaconMinor)
	}

	// 4. Create the product menu
	_, err = tx.Exec(
		`INSERT INTO product_menus (id, business_id, name, description, is_active, display_order, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 1, 0, ?, ?)`,
		cfg.MenuID, cfg.BusinessID, cfg.MenuName, cfg.MenuDesc, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed product menu: %w", err)
	}
	log.Printf("🏪 Seeded product menu: %s", cfg.MenuName)

	// 5. Create categories, items, modifier groups, and modifiers
	totalItems := 0
	totalModifiers := 0
	for _, cat := range cfg.Categories {
		_, err = tx.Exec(
			`INSERT INTO categories (id, menu_id, name, description, is_available, display_order, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 1, ?, ?, ?)`,
			cat.ID, cfg.MenuID, cat.Name, cat.Desc, cat.Order, now, now,
		)
		if err != nil {
			return fmt.Errorf("failed to seed category %s: %w", cat.Name, err)
		}

		for _, item := range cat.Items {
			// Default dietary tags to empty array if not set
			dietaryTags := item.DietaryTags
			if dietaryTags == "" {
				dietaryTags = "[]"
			}

			// Realistic prep times drive the pickup estimate (contracts/pickup.yaml).
			prepMinutes := item.PrepMinutes
			if prepMinutes == 0 {
				prepMinutes = DefaultItemPrepMinutes
			}

			_, err = tx.Exec(
				`INSERT INTO items (id, category_id, name, description, price_minor_units, currency_code, dietary_tags, is_available, is_sold_out, display_order, prep_time_minutes, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, 'USD', ?, 1, 0, ?, ?, ?, ?)`,
				item.ID, cat.ID, item.Name, item.Desc, item.PriceMinor, dietaryTags, item.Order, prepMinutes, now, now,
			)
			if err != nil {
				return fmt.Errorf("failed to seed item %s: %w", item.Name, err)
			}
			totalItems++

			// Create modifier groups and their modifiers for this item
			for _, mg := range item.ModifierGroups {
				_, err = tx.Exec(
					`INSERT INTO modifier_groups (id, item_id, name, min_selections, max_selections, is_available, display_order, created_at, updated_at)
					 VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?)`,
					mg.ID, item.ID, mg.Name, mg.Min, mg.Max, mg.Order, now, now,
				)
				if err != nil {
					return fmt.Errorf("failed to seed modifier group %s: %w", mg.Name, err)
				}

				for _, mod := range mg.Modifiers {
					_, err = tx.Exec(
						`INSERT INTO modifiers (id, modifier_group_id, name, price_adjustment_minor_units, is_available, is_default, display_order, created_at, updated_at)
						 VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?)`,
						mod.ID, mg.ID, mod.Name, mod.PriceAdj, mod.IsDefault, mod.Order, now, now,
					)
					if err != nil {
						return fmt.Errorf("failed to seed modifier %s: %w", mod.Name, err)
					}
					totalModifiers++
				}
			}
		}
	}
	log.Printf("🏪 Seeded %d categories, %d items, %d modifiers", len(cfg.Categories), totalItems, totalModifiers)

	// 6. Create the loyalty program
	_, err = tx.Exec(
		`INSERT INTO loyalty_programs (id, business_id, name, points_multiplier, reward_threshold, reward_description, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		cfg.LoyaltyID, cfg.BusinessID, cfg.LoyaltyName,
		cfg.PointsMultiplier, cfg.RewardThreshold, cfg.RewardDescription, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed loyalty program: %w", err)
	}
	log.Printf("🏪 Seeded loyalty program: %s (%d pts → %s)", cfg.LoyaltyName, cfg.RewardThreshold, cfg.RewardDescription)

	// 7. Create the test customer with sharing settings
	_, err = tx.Exec(
		`INSERT INTO customers (id, first_name, created_at, updated_at)
		 VALUES (?, ?, ?, ?)`,
		cfg.CustomerID, cfg.CustomerName, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed test customer: %w", err)
	}

	_, err = tx.Exec(
		`INSERT INTO customer_sharing_settings (customer_id, sharing_level, blocked_businesses, created_at, updated_at)
		 VALUES (?, ?, '[]', ?, ?)`,
		cfg.CustomerID, cfg.SharingLevel, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed customer sharing settings: %w", err)
	}

	// 8. Create a loyalty membership for the test customer with some points
	membershipID := "lm000000-0000-0000-0000-000000000001"
	_, err = tx.Exec(
		`INSERT INTO loyalty_memberships (id, customer_id, business_id, points_balance, joined_at, last_activity_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		membershipID, cfg.CustomerID, cfg.BusinessID, cfg.CustomerPoints, now, now,
	)
	if err != nil {
		return fmt.Errorf("failed to seed loyalty membership: %w", err)
	}
	log.Printf("🏪 Seeded test customer: %s (%d loyalty points)", cfg.CustomerName, cfg.CustomerPoints)

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit shop seed transaction: %w", err)
	}

	log.Printf("🏪 Shop seed data loaded successfully!")
	return nil
}

// shopSeedEntityCounts returns the expected counts for all seeded entities.
// Used by tests to verify the seed created everything correctly.
func shopSeedEntityCounts() map[string]int {
	cfg := ShopSeedConfig
	itemCount := 0
	modGroupCount := 0
	modCount := 0
	for _, cat := range cfg.Categories {
		itemCount += len(cat.Items)
		for _, item := range cat.Items {
			modGroupCount += len(item.ModifierGroups)
			for _, mg := range item.ModifierGroups {
				modCount += len(mg.Modifiers)
			}
		}
	}
	return map[string]int{
		"businesses":       1,
		"locations":        1,
		"rooms":            len(cfg.Rooms),
		"product_menus":    1,
		"categories":       len(cfg.Categories),
		"items":            itemCount,
		"modifier_groups":  modGroupCount,
		"modifiers":        modCount,
		"loyalty_programs": 1,
		"customers":        1,
		"loyalty_memberships": 1,
	}
}

