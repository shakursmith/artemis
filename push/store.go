package push

import (
	"database/sql"
	"fmt"
	"time"
)

// Device is one row of push_devices.
type Device struct {
	Token       string
	Platform    string
	Environment string
	Role        string
	CustomerID  string // "" unless Role == customer
	LocationID  string // "" unless Role == staff
}

// Store reads and writes the push_devices table.
type Store struct {
	DB *sql.DB
	// Now is the clock used for created/updated/last_seen timestamps.
	// nil means time.Now.
	Now func() time.Time
}

// NewStore returns a Store using the real clock.
func NewStore(db *sql.DB) *Store { return &Store{DB: db} }

func (s *Store) now() time.Time {
	if s.Now == nil {
		return time.Now().UTC()
	}
	return s.Now().UTC()
}

// Upsert registers a device, keyed on token. Registering an existing token
// replaces its environment/role/ids (a device switching between customer and
// business mode) and bumps updated_at/last_seen_at, but keeps created_at.
// The caller validates the fields; the id that doesn't match the role must
// already be "" so it's stored as NULL.
func (s *Store) Upsert(d Device) error {
	now := s.now()
	_, err := s.DB.Exec(`INSERT INTO push_devices
			(token, platform, environment, role, customer_id, location_id, created_at, updated_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(token) DO UPDATE SET
			platform = excluded.platform,
			environment = excluded.environment,
			role = excluded.role,
			customer_id = excluded.customer_id,
			location_id = excluded.location_id,
			updated_at = excluded.updated_at,
			last_seen_at = excluded.last_seen_at`,
		d.Token, d.Platform, d.Environment, d.Role, nullable(d.CustomerID), nullable(d.LocationID), now, now, now)
	if err != nil {
		return fmt.Errorf("upsert push device: %w", err)
	}
	return nil
}

// Delete removes a token. Deleting an unknown token is not an error (the
// endpoint is idempotent, and the dispatcher may race with a sign-out).
func (s *Store) Delete(token string) error {
	if _, err := s.DB.Exec(`DELETE FROM push_devices WHERE token = ?`, token); err != nil {
		return fmt.Errorf("delete push device: %w", err)
	}
	return nil
}

// Get returns one device, or (nil, nil) when the token isn't registered.
func (s *Store) Get(token string) (*Device, error) {
	devices, err := s.query(`WHERE token = ?`, token)
	if err != nil || len(devices) == 0 {
		return nil, err
	}
	return &devices[0], nil
}

// CustomerDevices returns every device registered as this customer.
func (s *Store) CustomerDevices(customerID string) ([]Device, error) {
	return s.query(`WHERE role = ? AND customer_id = ?`, RoleCustomer, customerID)
}

// StaffDevices returns every staff device registered for this location.
func (s *Store) StaffDevices(locationID string) ([]Device, error) {
	return s.query(`WHERE role = ? AND location_id = ?`, RoleStaff, locationID)
}

// query runs SELECT … FROM push_devices <where> and scans the rows.
func (s *Store) query(where string, args ...any) ([]Device, error) {
	rows, err := s.DB.Query(`SELECT token, platform, environment, role,
			COALESCE(customer_id, ''), COALESCE(location_id, '')
		FROM push_devices `+where+` ORDER BY token`, args...)
	if err != nil {
		return nil, fmt.Errorf("query push devices: %w", err)
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.Token, &d.Platform, &d.Environment, &d.Role, &d.CustomerID, &d.LocationID); err != nil {
			return nil, fmt.Errorf("scan push device: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// nullable maps "" to SQL NULL.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
