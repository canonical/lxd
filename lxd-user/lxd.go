package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/revert"
)

func lxdIsConfigured(client lxd.InstanceServer) (bool, error) {
	// Look for networks.
	networks, err := client.GetNetworkNames()
	if err != nil {
		return false, fmt.Errorf("Failed listing networks: %w", err)
	}

	if !slices.Contains(networks, "lxdbr0") {
		// Couldn't find lxdbr0.
		return false, nil
	}

	// Look for storage pools.
	pools, err := client.GetStoragePoolNames()
	if err != nil {
		return false, fmt.Errorf("Failed listing storage pools: %w", err)
	}

	if !slices.Contains(pools, "default") {
		// No storage pool found.
		return false, nil
	}

	return true, nil
}

func lxdInitialConfiguration(client lxd.InstanceServer) error {
	// Load current server config.
	info, _, err := client.GetServer()
	if err != nil {
		return fmt.Errorf("Failed getting server info: %w", err)
	}

	availableBackends := util.AvailableStorageDrivers(info.Environment.StorageSupportedDrivers, util.PoolTypeLocal)

	// Load the default profile.
	profile, profileEtag, err := client.GetProfile("default")
	if err != nil {
		return fmt.Errorf("Failed loading default profile: %w", err)
	}

	// Look for storage pools.
	pools, err := client.GetStoragePools()
	if err != nil {
		return fmt.Errorf("Failed listing storage pools: %w", err)
	}

	if len(pools) == 0 {
		pool := api.StoragePoolsPost{
			Config: map[string]string{},
			Name:   "default",
		}

		// Check if ZFS supported.
		if slices.Contains(availableBackends, "zfs") {
			pool.Driver = "zfs"

			// Check if zsys.
			poolName, _ := shared.RunCommand(context.TODO(), "zpool", "get", "-H", "-o", "value", "name", "rpool")
			if strings.TrimSpace(poolName) == "rpool" {
				pool.Config["source"] = "rpool/lxd"
			}
		} else {
			// Fallback to dir backend.
			pool.Driver = "dir"
		}

		// Create the storage pool.
		op, err := client.CreateStoragePool(pool)
		if err == nil {
			err = op.Wait()
		}

		if err != nil {
			return fmt.Errorf("Failed creating storage pool: %w", err)
		}

		// Add to default profile in default project, unless it already has a root disk.
		_, hasRoot := profile.Devices["root"]
		for _, device := range profile.Devices {
			if device["type"] == "disk" && device["path"] == "/" {
				hasRoot = true
				break
			}
		}

		if !hasRoot {
			profile.Devices["root"] = map[string]string{
				"type": "disk",
				"pool": "default",
				"path": "/",
			}
		}
	}

	// Look for networks.
	networks, err := client.GetNetworks()
	if err != nil {
		return fmt.Errorf("Failed listing networks: %w", err)
	}

	found := false
	for _, network := range networks {
		if network.Managed {
			found = true
			break
		}
	}

	if !found {
		// Create lxdbr0.
		network := api.NetworksPost{
			Config: map[string]string{},
			Type:   "bridge",
			Name:   "lxdbr0",
		}

		op, err := client.CreateNetwork(network)
		if err == nil {
			err = op.Wait()
		}

		if err != nil {
			return fmt.Errorf("Failed creating network: %w", err)
		}

		// Add to default profile in default project, unless it already has a NIC.
		_, hasNIC := profile.Devices["eth0"]
		for _, device := range profile.Devices {
			if device["type"] == "nic" {
				hasNIC = true
				break
			}
		}

		if !hasNIC {
			profile.Devices["eth0"] = map[string]string{
				"type":    "nic",
				"network": "lxdbr0",
				"name":    "eth0",
			}
		}
	}

	// Update the default profile.
	op, err := client.UpdateProfile("default", profile.Writable(), profileEtag)
	if err == nil {
		err = op.Wait()
	}

	if err != nil {
		return fmt.Errorf("Failed updating default profile: %w", err)
	}

	return nil
}

func lxdSetupUser(uid uint32) error {
	projectName := fmt.Sprint("user-", uid)
	networkName := fmt.Sprint("lxdbr-", uid)
	userPath := filepath.Join("users", strconv.FormatUint(uint64(uid), 10))

	// User account.
	out, err := shared.RunCommand(context.TODO(), "getent", "passwd", strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return fmt.Errorf("Failed retrieving user information: %w", err)
	}

	pw := strings.Split(out, ":")
	if len(pw) != 7 {
		return errors.New("Invalid user entry")
	}

	// Setup reverter.
	revert := revert.New()
	defer revert.Fail()

	// Create certificate directory.
	err = os.MkdirAll(userPath, 0700)
	if err != nil {
		return fmt.Errorf("Failed creating user directory: %w", err)
	}

	revert.Add(func() { _ = os.RemoveAll(userPath) })

	// Generate certificate.
	err = shared.FindOrGenCert(filepath.Join(userPath, "client.crt"), filepath.Join(userPath, "client.key"), true, shared.CertOptions{})
	if err != nil {
		return fmt.Errorf("Failed generating user certificate: %w", err)
	}

	// Connect to LXD.
	client, err := lxd.ConnectLXDUnix("", nil)
	if err != nil {
		return fmt.Errorf("Cannot connect to LXD: %w", err)
	}

	_, _, _ = client.GetServer()

	// Setup the project (with restrictions).
	projects, err := client.GetProjectNames()
	if err != nil {
		return fmt.Errorf("Cannot retrieve project list: %w", err)
	}

	if !slices.Contains(projects, projectName) {
		// Create the project.
		err := client.CreateProject(api.ProjectsPost{
			Name:        projectName,
			Description: fmt.Sprintf("User restricted project for %q (%s)", pw[0], pw[2]),
			Config: map[string]string{
				"features.images":               "true",
				"features.networks":             "false",
				"features.networks.zones":       "true",
				"features.profiles":             "true",
				"features.storage.volumes":      "true",
				"features.storage.buckets":      "true",
				"restricted":                    "true",
				"restricted.containers.nesting": "allow",
				"restricted.devices.disk":       "allow",
				"restricted.devices.disk.paths": pw[5],
				"restricted.devices.gpu":        "allow",
				"restricted.idmap.uid":          pw[2],
				"restricted.idmap.gid":          pw[3],
				"restricted.networks.access":    networkName,
			},
		})
		if err != nil {
			return fmt.Errorf("Cannot create project: %w", err)
		}

		revert.Add(func() {
			op, err := client.DeleteProject(projectName, false)
			if err == nil {
				_ = op.Wait()
			}
		})
	}

	// Parse the certificate.
	x509Cert, err := shared.ReadCert(filepath.Join(userPath, "client.crt"))
	if err != nil {
		return fmt.Errorf("Cannot read user certificate: %w", err)
	}

	// Add the certificate to the trust store.
	err = client.CreateCertificate(api.CertificatesPost{
		Name:        fmt.Sprint("lxd-user-", uid),
		Type:        "client",
		Restricted:  true,
		Projects:    []string{projectName},
		Certificate: base64.StdEncoding.EncodeToString(x509Cert.Raw),
	})
	if err != nil {
		return fmt.Errorf("Cannot add user certificate: %w", err)
	}

	revert.Add(func() { _ = client.DeleteCertificate(shared.CertFingerprint(x509Cert)) })

	// Create user-specific bridge.
	network := api.NetworksPost{
		Config:      map[string]string{},
		Type:        "bridge",
		Name:        networkName,
		Description: fmt.Sprint("Network for user restricted project user-", projectName),
	}

	networkOp, err := client.CreateNetwork(network)
	if err == nil {
		err = networkOp.Wait()
	}

	if err != nil {
		return fmt.Errorf("Failed creating network: %w", err)
	}

	// Setup default profile.
	op, err := client.UseProject(projectName).UpdateProfile("default", api.ProfilePut{
		Description: "Default LXD profile",
		Config: map[string]string{
			"raw.idmap": fmt.Sprintf("uid %s %s\ngid %s %s", pw[2], pw[2], pw[3], pw[3]),
		},
		Devices: map[string]map[string]string{
			"root": {
				"type": "disk",
				"path": "/",
				"pool": "default",
			},
			"eth0": {
				"type":    "nic",
				"name":    "eth0",
				"network": networkName,
			},
		},
	}, "")
	if err == nil {
		err = op.Wait()
	}

	if err != nil {
		return fmt.Errorf("Cannot update the default profile: %w", err)
	}

	revert.Success()
	return nil
}
