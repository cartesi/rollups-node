// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// This binary generates the Go bindings for the Cartesi Rollups contracts.
// This binary should be called with `go generate` in the parent dir.
// The Makefile extracts the release artifacts before this generator runs.
// It reads their ABIs and generates the Go bindings with bind.Bind.
// It stores the bindings in the current directory and factory deployment fixtures in test/integration/testdata.
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
)

const rollupsContractsPath = "../../rollups-contracts/"
const rollupsPrtContractsPath = "../../rollups-prt-contracts/"
const integrationTestDataPath = "../../test/integration/testdata/"

type contractBinding struct {
	jsonPath string
	typeName string
}

var bindings = []contractBinding{
	{
		jsonPath: rollupsContractsPath + "IAuthorityFactory.sol/IAuthorityFactory.json",
		typeName: "IAuthorityFactory",
	},
	{
		jsonPath: rollupsContractsPath + "IAuthority.sol/IAuthority.json",
		typeName: "IAuthority",
	},
	{
		jsonPath: rollupsContractsPath + "IConsensus.sol/IConsensus.json",
		typeName: "IConsensus",
	},
	{
		jsonPath: rollupsContractsPath + "IQuorum.sol/IQuorum.json",
		typeName: "IQuorum",
	},
	{
		jsonPath: rollupsContractsPath + "IQuorumFactory.sol/IQuorumFactory.json",
		typeName: "IQuorumFactory",
	},
	{
		jsonPath: rollupsContractsPath + "IApplication.sol/IApplication.json",
		typeName: "IApplication",
	},
	{
		jsonPath: rollupsContractsPath + "IApplicationFactory.sol/IApplicationFactory.json",
		typeName: "IApplicationFactory",
	},
	{
		jsonPath: rollupsContractsPath + "ISelfHostedApplicationFactory.sol/ISelfHostedApplicationFactory.json",
		typeName: "ISelfHostedApplicationFactory",
	},
	{
		jsonPath: rollupsContractsPath + "IInputBox.sol/IInputBox.json",
		typeName: "IInputBox",
	},
	{
		jsonPath: rollupsContractsPath + "Inputs.sol/Inputs.json",
		typeName: "Inputs",
	},
	{
		jsonPath: rollupsContractsPath + "Outputs.sol/Outputs.json",
		typeName: "Outputs",
	},
	{
		jsonPath: rollupsContractsPath + "IUsdWithdrawalOutputBuilder.sol/IUsdWithdrawalOutputBuilder.json",
		typeName: "IUsdWithdrawalOutputBuilder",
	},
	{
		jsonPath: rollupsContractsPath + "IERC20Metadata.sol/IERC20Metadata.json",
		typeName: "IERC20Metadata",
	},
	{
		jsonPath: rollupsContractsPath + "IErc20Portal.sol/IErc20Portal.json",
		typeName: "IErc20Portal",
	},
	{
		jsonPath: rollupsContractsPath + "draft-IERC6093.sol/IERC20Errors.json",
		typeName: "IERC20Errors",
	},
	{
		jsonPath: rollupsPrtContractsPath + "prt/contracts/out/ITournament.sol/ITournament.json",
		typeName: "ITournament",
	},
	{
		jsonPath: rollupsPrtContractsPath + "prt/contracts/out/IMultiLevelTournamentFactory.sol/IMultiLevelTournamentFactory.json",
		typeName: "IMultiLevelTournamentFactory",
	},
	{
		jsonPath: rollupsPrtContractsPath + "prt/contracts/out/CartesiStateTransition.sol/CartesiStateTransition.json",
		typeName: "CartesiStateTransition",
	},
	{
		jsonPath: rollupsPrtContractsPath + "cartesi-rollups/contracts/out/IDaveConsensus.sol/IDaveConsensus.json",
		typeName: "IDaveConsensus",
	},
	{
		jsonPath: rollupsPrtContractsPath + "cartesi-rollups/contracts/out/IDaveAppFactory.sol/IDaveAppFactory.json",
		typeName: "IDaveAppFactory",
	},
}

type factoryFixture struct {
	jsonPath string
	name     string
}

// Only tests deploy these factories. Keep their constructor ABI and creation
// bytecode together in testdata, from the same pinned source as the bindings.
var factoryFixtures = []factoryFixture{
	{
		jsonPath: rollupsPrtContractsPath + "prt/contracts/out/MultiLevelTournamentFactory.sol/MultiLevelTournamentFactory.json",
		name:     "multilevel_tournament_factory",
	},
	{
		jsonPath: rollupsPrtContractsPath + "cartesi-rollups/contracts/out/DaveAppFactory.sol/DaveAppFactory.json",
		name:     "dave_app_factory",
	},
}

func main() {
	files := make(map[string]bool)
	for _, b := range bindings {
		files[b.jsonPath] = true
	}
	for _, f := range factoryFixtures {
		files[f.jsonPath] = true
	}
	contents := readFilesFromDir(files)

	for _, b := range bindings {
		content := contents[b.jsonPath]
		if content == nil {
			log.Fatal("missing contents for ", b.jsonPath)
		}
		generateBinding(b, content)
	}
	for _, f := range factoryFixtures {
		generateFactoryFixture(f, contents[f.jsonPath])
	}
}

func generateFactoryFixture(f factoryFixture, contents []byte) {
	var artifact struct {
		ABI      []json.RawMessage `json:"abi"`
		Bytecode struct {
			Object         string                     `json:"object"`
			LinkReferences map[string]json.RawMessage `json:"linkReferences"`
		} `json:"bytecode"`
	}
	checkErr("decode "+f.jsonPath, json.Unmarshal(contents, &artifact))
	code := strings.TrimPrefix(artifact.Bytecode.Object, "0x")
	if code == "" || len(artifact.Bytecode.LinkReferences) != 0 {
		log.Fatal("factory fixture requires self-contained creation bytecode: ", f.jsonPath)
	}
	_, err := hex.DecodeString(code)
	checkErr("read creation bytecode from "+f.jsonPath, err)

	var constructors []json.RawMessage
	for _, entry := range artifact.ABI {
		var abiEntry struct {
			Type string `json:"type"`
		}
		checkErr("decode ABI entry from "+f.jsonPath, json.Unmarshal(entry, &abiEntry))
		if abiEntry.Type == "constructor" {
			constructors = append(constructors, entry)
		}
	}
	if len(constructors) != 1 {
		log.Fatal("factory fixture requires exactly one constructor: ", f.jsonPath)
	}
	constructorABI, err := json.MarshalIndent(constructors, "", "  ")
	checkErr("encode constructor ABI for "+f.name, err)
	writeFactoryFixture(f.name+"_constructor.json", constructorABI)
	writeFactoryFixture(f.name+"_bytecode.hex", []byte(code))
}

func writeFactoryFixture(name string, contents []byte) {
	path := filepath.Join(integrationTestDataPath, name)
	const sourceMode = 0664
	checkErr("write factory fixture "+path, os.WriteFile(path, append(contents, '\n'), sourceMode))
	checkErr("setting factory fixture permissions", os.Chmod(path, sourceMode))
}

// Exit if there is any error.
func checkErr(context string, err any) {
	if err != nil {
		log.Fatal(context, ": ", err)
	}
}

// Read the required files from the directory.
// Return a map with the file contents.
func readFilesFromDir(files map[string]bool) map[string][]byte {
	contents := make(map[string][]byte)
	for fileName := range files {
		fileFullPath, err := filepath.Abs(fileName)
		if err != nil {
			log.Fatal(err)
		}
		data, err := os.ReadFile(fileFullPath)
		checkErr("read file", err)
		contents[fileName] = data
	}
	return contents
}

// Get the .abi key from the json
func getAbi(rawJson []byte) []byte {
	var contents struct {
		Abi json.RawMessage `json:"abi"`
	}
	err := json.Unmarshal(rawJson, &contents)
	checkErr("decode json", err)
	return contents.Abi
}

// Check whether file exists.
func fileExists(filePath string) bool {
	_, err := os.Stat(filePath)
	return !errors.Is(err, fs.ErrNotExist)
}

// Generate the Go bindings for the contracts.
func generateBinding(b contractBinding, content []byte) {
	var (
		pkg     = strings.ToLower(b.typeName)
		sigs    []map[string]string
		abis    = []string{string(getAbi(content))}
		bins    = []string{""}
		types   = []string{b.typeName}
		libs    = make(map[string]string)
		aliases = make(map[string]string)
	)
	code, err := bind.Bind(types, abis, bins, sigs, pkg, libs, aliases)
	checkErr("generate binding", err)

	if fileExists(pkg) {
		err := os.RemoveAll(pkg)
		checkErr("removing dir", err)
	}

	// Generated source is shared by developers in the same group. Set the
	// final modes explicitly so the caller's umask does not remove group write.
	const dirMode = 0775
	err = os.Mkdir(pkg, dirMode)
	checkErr("creating dir", err)
	err = os.Chmod(pkg, dirMode)
	checkErr("setting dir permissions", err)

	const fileMode = 0664
	filePath := pkg + "/" + pkg + ".go"
	err = os.WriteFile(filePath, []byte(code), fileMode)
	checkErr("write binding file", err)
	err = os.Chmod(filePath, fileMode)
	checkErr("setting binding permissions", err)

	log.Print("generated binding for ", filePath)
}
