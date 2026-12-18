package zone

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/miekg/dns"

	"github.com/canonical/lxd/lxd/cluster/request"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
)

func (d *zone) AddRecord(req api.NetworkZoneRecordsPost) error {
	err := validateZoneFileName(req.Name + "." + d.info.Name)
	if err != nil {
		return fmt.Errorf("Invalid record name %q: %w", req.Name, err)
	}

	// Validate.
	err = d.validateRecordConfig(req.NetworkZoneRecordPut)
	if err != nil {
		return err
	}

	// Validate entries.
	err = d.validateEntries(req.NetworkZoneRecordPut)
	if err != nil {
		return err
	}

	// Add the new record.
	_, err = d.state.DB.Cluster.CreateNetworkZoneRecord(d.id, req)
	if err != nil {
		return err
	}

	return nil
}

func (d *zone) GetRecords() ([]api.NetworkZoneRecord, error) {
	// Get the record names.
	names, err := d.state.DB.Cluster.GetNetworkZoneRecordNames(d.id)
	if err != nil {
		return nil, err
	}

	// Load all the records.
	records := []api.NetworkZoneRecord{}
	for _, name := range names {
		_, record, err := d.state.DB.Cluster.GetNetworkZoneRecord(d.id, name)
		if err != nil {
			return nil, err
		}

		records = append(records, *record)
	}

	return records, nil
}

func (d *zone) GetRecord(name string) (*api.NetworkZoneRecord, error) {
	// Get the record.
	_, record, err := d.state.DB.Cluster.GetNetworkZoneRecord(d.id, name)
	if err != nil {
		return nil, err
	}

	return record, nil
}

func (d *zone) UpdateRecord(name string, req api.NetworkZoneRecordPut, clientType request.ClientType) error {
	// Validate.
	err := d.validateRecordConfig(req)
	if err != nil {
		return err
	}

	// Validate entries.
	err = d.validateEntries(req)
	if err != nil {
		return err
	}

	// Get the record.
	id, _, err := d.state.DB.Cluster.GetNetworkZoneRecord(d.id, name)
	if err != nil {
		return err
	}

	// Update the record.
	err = d.state.DB.Cluster.UpdateNetworkZoneRecord(id, req)
	if err != nil {
		return err
	}

	return nil
}

func (d *zone) DeleteRecord(name string) error {
	// Get the record.
	id, _, err := d.state.DB.Cluster.GetNetworkZoneRecord(d.id, name)
	if err != nil {
		return err
	}

	// Delete the record.
	err = d.state.DB.Cluster.DeleteNetworkZoneRecord(id)
	if err != nil {
		return err
	}

	return nil
}

// validateRecordConfig checks the config and rules are valid.
func (d *zone) validateRecordConfig(info api.NetworkZoneRecordPut) error {
	rules := map[string]func(value string) error{}

	err := d.validateConfigMap(info.Config, rules)
	if err != nil {
		return err
	}

	return nil
}

// validateEntries checks the validity of the DNS entries.
func (d *zone) validateEntries(info api.NetworkZoneRecordPut) error {
	uniqueEntries := make([]string, 0, len(info.Entries))

	for _, entry := range info.Entries {
		if entry.TTL == 0 {
			entry.TTL = 300
		}

		// RFC 1035 defines TTL as a 32-bit unsigned integer.  The API field is
		// uint64, so values above math.MaxUint32 must be rejected explicitly;
		// miekg/dns parses the TTL with uint32 arithmetic and silently wraps
		// without returning an error.
		if entry.TTL > math.MaxUint32 {
			return fmt.Errorf("TTL value %d exceeds the maximum allowed value of %d", entry.TTL, uint64(math.MaxUint32))
		}

		// The entry is written into the zone file as one line, which must hold exactly one record.
		// A line break could add a directive such as "$ORIGIN", which the parser applies without returning a record.
		if strings.ContainsAny(entry.Type+entry.Value, "\r\n") {
			return errors.New("Bad zone record entry: Must not contain line breaks")
		}

		zp := dns.NewZoneParser(strings.NewReader(fmt.Sprintf("record %d IN %s %s\n", entry.TTL, entry.Type, entry.Value)), ".", "")
		records := 0
		for records < 2 {
			_, ok := zp.Next()
			if !ok {
				break
			}

			records++
		}

		err := zp.Err()
		if err != nil {
			return fmt.Errorf("Bad zone record entry: %w", err)
		}

		if records != 1 {
			return errors.New("Bad zone record entry: Must be exactly one record")
		}

		entryID := entry.Type + "/" + entry.Value
		if shared.StringInSlice(entryID, uniqueEntries) {
			return fmt.Errorf("Duplicate record for type %q and value %q", entry.Type, entry.Value)
		}

		uniqueEntries = append(uniqueEntries, entryID)
	}

	return nil
}
