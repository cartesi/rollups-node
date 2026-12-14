// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/cartesi/rollups-node/cmd/cartesi-rollups-cli/util"
	"github.com/cartesi/rollups-node/internal/cli"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplicationfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/iauthorityfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveappfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/iquorumfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/iselfhostedapplicationfactory"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/spf13/cobra"
)

var (
	applicationConsensusAddressParam string
	applicationEnableParam           bool
	applicationOwnerAddressParam     string
	applicationRegisterParam         bool
	applicationTemplateHashParam     string
	factoryAddressParam              string
	executionParametersFileParam     string
	prtFactoryAddressParam           string
	deploymentTypePRT                bool
)

var applicationCmd = &cobra.Command{
	Use:   "application [application-name] [template-path]",
	Short: "Deploy a new application and register it into the database",

	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 2 { //nolint:mnd // The command accepts at most two positional arguments.
			return fmt.Errorf("error on argument count. Expected at most two positional arguments")
		}
		return cobra.OnlyValidArgs(cmd, args)
	},
	Example: applicationExamples,
	Run:     runDeployApplication,
	PreRunE: validateApplicationDeployment,
	Long: `
With --register, the command refuses to register an application whose InputBox
holds inputs of it before the scan start block: the later of the application
and InputBox deployment blocks. For PRT, the earlier of the application and
consensus deployment blocks takes the place of the application deployment
block. The node does not support such an application. The deployed contracts
stay on chain.

Supported Environment Variables:
  CARTESI_DATABASE_CONNECTION                                Database connection string
  CARTESI_BLOCKCHAIN_HTTP_ENDPOINT                           Blockchain HTTP endpoint
  CARTESI_CONTRACTS_INPUT_BOX_ADDRESS                        Input Box contract address
  CARTESI_CONTRACTS_APPLICATION_FACTORY_ADDRESS              Application Factory address
  CARTESI_CONTRACTS_SELF_HOSTED_APPLICATION_FACTORY_ADDRESS  Self Hosted Application Factory address
  CARTESI_CONTRACTS_DAVE_APP_FACTORY_ADDRESS                 Dave Application Factory address`,
}

//nolint:lll // Long CLI examples are kept copy-pasteable.
const applicationExamples = `
# deploy both application and authority contracts together via self hosted application contract, then register the application
 - cartesi-rollups-cli deploy application echo-dapp applications/echo-dapp/

# deploy an application contract using an existing consensus, then register the application
 - cartesi-rollups-cli deploy application echo-dapp applications/echo-dapp/ --consensus=0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA

# deploy an application contract with a PRT consensus, then register the application
 - cli deploy application echo-dapp applications/echo-dapp/ --prt

# deploy a PRT application with two sentry slots and a manager that can rotate their addresses
 - cartesi-rollups-cli deploy application echo-dapp applications/echo-dapp/ --prt --claim-staging-period=300 --sentry-manager=0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA --sentries=0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB,0xCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC

# deploy but don't register into the database
 - cartesi-rollups-cli deploy application echo-dapp applications/echo-dapp/ --register=false

# deploy and register into the database, but disabled
 - cartesi-rollups-cli deploy application echo-dapp applications/echo-dapp/ --enable=false

# deploy an application without a machine template path (both application-name and template-path may be omitted in this case)
 - cartesi-rollups-cli deploy application --template-hash=0x0000000000000000000000000000000000000000000000000000000000000000 --register=false`

func init() {
	applicationCmd.Flags().StringVarP(&applicationConsensusAddressParam, "consensus", "c", "",
		"Consensus address. A new authority consensus will be created if this field is left empty.")
	applicationCmd.Flags().StringVarP(&factoryAddressParam, "factory", "f", "",
		"Application factory address. Default value is retrieved from configuration.")
	applicationCmd.Flags().StringVarP(&prtFactoryAddressParam, "prt-factory", "", "",
		"PRT Application factory address. Default value is retrieved from configuration.")
	applicationCmd.Flags().StringVarP(&applicationOwnerAddressParam, "application-owner", "o", "",
		"Application owner address. If not defined, it will be derived from the auth method.")
	applicationCmd.Flags().StringVarP(&applicationTemplateHashParam, "template-hash", "H", "",
		"Template hash. If not provided, it will be read from the template path")
	applicationCmd.Flags().BoolVarP(&applicationRegisterParam, "register", "r", true,
		"Register the application into the database")
	applicationCmd.Flags().StringVarP(&executionParametersFileParam, "execution-parameters-file", "", "",
		"JSON encoded execution parameters of the application. Default values will be used if not defined.")
	cli.AddSnapshotGapInputsFlag(applicationCmd)
	applicationCmd.Flags().BoolVarP(&applicationEnableParam, "enable", "e", true,
		"Start processing the application, requires 'register=true'.")
	applicationCmd.Flags().StringVarP(&authorityOwnerAddressParam, "authority-owner", "O", "",
		"Authority Owner address. If not defined, it will be derived from the auth method.")
	applicationCmd.Flags().BoolVarP(&deploymentTypePRT, "prt", "", false,
		"Deploy a PRT application.")
	addPRTSentryFlags(applicationCmd)

	origHelpFunc := applicationCmd.HelpFunc()
	applicationCmd.SetHelpFunc(func(command *cobra.Command, strings []string) {
		command.Flags().Lookup("epoch-length").Hidden = false
		command.Flags().Lookup("salt").Hidden = false
		command.Flags().Lookup("json").Hidden = false
		command.Flags().Lookup("verbose").Hidden = false
		origHelpFunc(command, strings)
	})
	cli.AddTransactionFlags(applicationCmd)
}

func validateApplicationDeployment(cmd *cobra.Command, args []string) error {
	prt, err := cmd.Flags().GetBool("prt")
	if err != nil {
		return err
	}
	if prt && cmd.Flags().Changed("consensus") {
		// --prt always deploys a new DaveConsensus, so --consensus would be
		// silently ignored.
		return fmt.Errorf("--prt and --consensus are mutually exclusive: --prt deploys a new PRT (Dave) consensus")
	}
	register, err := cmd.Flags().GetBool("register")
	if err != nil {
		return err
	}
	noWait, err := cmd.Flags().GetBool("no-wait")
	if err != nil {
		return err
	}
	if noWait && register {
		return fmt.Errorf("--no-wait requires --register=false; registration needs a confirmed deployment")
	}
	if register && len(args) < 1 {
		return fmt.Errorf("missing application name: positional argument [application-name] is required when --register=true")
	}
	if !cmd.Flags().Changed("template-hash") && len(args) < 2 {
		return fmt.Errorf("missing template: provide either positional [template-path] or --template-hash")
	}
	_, _, err = parsePRTSentryConfig(cmd)
	return err
}

func runDeployApplication(cmd *cobra.Command, args []string) {
	applicationName := ""
	templateURI := ""

	ctx := cmd.Context()

	ethEndpoint, err := config.GetBlockchainHttpEndpoint()
	cobra.CheckErr(err)

	client, err := cli.DialBlockchain(ctx, ethEndpoint)
	cobra.CheckErr(err)
	defer client.Close()

	chainID, err := client.ChainID(ctx)
	cobra.CheckErr(err)

	txOpts, err := cli.GetTransactOpts(ctx, chainID)
	cobra.CheckErr(err)

	// pre deployment checks
	if len(args) >= 1 {
		applicationName = args[0]
	}
	if len(args) >= 2 { //nolint:mnd // The optional second argument is the template path.
		templateURI = args[1]
	}

	if applicationRegisterParam {
		// check if name is valid and available before deploying
		applicationName, err = config.ToApplicationNameFromString(applicationName)
		cobra.CheckErr(err)

		dsn, err := config.GetDatabaseConnection()
		cobra.CheckErr(err)
		repo, err := cli.OpenRepository(ctx, dsn)
		cobra.CheckErr(err)
		defer repo.Close()

		applicationInUse, err := repo.GetApplication(ctx, applicationName)
		cobra.CheckErr(err)

		if applicationInUse != nil {
			cobra.CheckErr(fmt.Errorf("application name is already in use: %v", applicationInUse.Name))
		}
	}

	consensus := model.Consensus_Authority
	var deployment ethutil.IApplicationDeployment
	switch {
	case deploymentTypePRT:
		consensus = model.Consensus_PRT
		deployment, err = buildPrtApplicationDeployment(cmd, args)
	case cmd.Flags().Changed("consensus"):
		request, buildErr := buildApplicationOnlyDeployment(ctx, cmd, args, client, txOpts)
		cobra.CheckErr(buildErr)
		consensus = model.Consensus(request.ConsensusType)
		deployment = request
	default:
		deployment, err = buildSelfhostedApplicationDeployment(ctx, cmd, args, client, txOpts)
	}
	cobra.CheckErr(err)

	if verboseParam {
		fmt.Fprint(os.Stderr, deployment)
		fmt.Fprintln(os.Stderr, "\twallet address:       ", txOpts.From)
	}

	application := model.Application{}
	application.Name = applicationName
	application.TemplateURI = templateURI
	application.Enabled = applicationEnableParam
	application.Status = model.ApplicationStatus_OK
	application.ConsensusType = consensus

	params, registration, err := cli.ApplicationExecutionParameters(cmd, executionParametersFileParam, consensus)
	cobra.CheckErr(err)
	application.ExecutionParameters = params
	if registration.WithExecutionParameters && verboseParam {
		fmt.Fprintln(os.Stderr, "loading execution parameters...success")
	}

	// factory check
	if verboseParam {
		fmt.Fprint(os.Stderr, "checking factory address...")
	}

	factoryAddress := deployment.GetFactoryAddress()
	data, err := client.CodeAt(ctx, factoryAddress, nil)
	cobra.CheckErr(err)

	if len(data) == 0 {
		cobra.CheckErr(fmt.Errorf("no code at the factory address: %v", factoryAddress))
	}
	if verboseParam {
		fmt.Fprint(os.Stderr, "success\n")
	}

	// deploy
	if verboseParam || !asJSONParam {
		fmt.Fprint(os.Stderr, "deploying...")
	}
	var tx *types.Transaction
	var receipt *types.Receipt
	applicationAddress, result, err := deployment.DeployWithTransaction(ctx, client, ethutil.NewStaticTransactOptsFactory(txOpts),
		func(
			ctx context.Context, opts *bind.TransactOpts, build func(*bind.TransactOpts) (*types.Transaction, error),
		) (*types.Receipt, error) {
			var err error
			tx, receipt, err = cli.Transact(ctx, cmd, client, opts, build)
			return receipt, err
		})
	// The revert surface spans the variant's factory plus the constructors it
	// invokes; selectors are content-matched, so passing every factory ABI is
	// harmless and covers all three deployment variants.
	cobra.CheckErr(cli.DecorateRevert(err,
		iapplicationfactory.IApplicationFactoryMetaData,
		iselfhostedapplicationfactory.ISelfHostedApplicationFactoryMetaData,
		iauthorityfactory.IAuthorityFactoryMetaData,
		iquorumfactory.IQuorumFactoryMetaData,
		idaveappfactory.IDaveAppFactoryMetaData,
	))
	if receipt == nil {
		cobra.CheckErr(checkPRTDeploymentTable(ctx, cmd, client, &application, receipt, applicationRegisterParam))
		cobra.CheckErr(writeDeploymentBroadcast(cmd, tx, applicationAddress))
		return
	}

	if verboseParam || !asJSONParam {
		fmt.Fprint(os.Stderr, "success\n")
	}

	cobra.CheckErr(applyDeploymentResult(&application, result))
	cobra.CheckErr(checkPRTDeploymentTable(ctx, cmd, client, &application, receipt, applicationRegisterParam))

	if applicationRegisterParam {
		if err := cli.CheckInputsBeforeScanStart(ctx, client, &application); err != nil {
			cobra.CheckErr(fmt.Errorf("application %s is deployed but not registered: %w",
				application.IApplicationAddress, err))
		}
		if verboseParam || !asJSONParam {
			fmt.Fprint(os.Stderr, "registering...")
		}
		dsn, err := config.GetDatabaseConnection()
		if err != nil {
			cobra.CheckErr(fmt.Errorf("failed to register application: %w", err))
		}

		repo, err := cli.OpenRepository(ctx, dsn)
		if err != nil {
			cobra.CheckErr(fmt.Errorf("failed to register application: %w", err))
		}
		defer repo.Close()

		appID, err := repo.CreateApplication(ctx, &application, registration)
		if err != nil {
			cobra.CheckErr(fmt.Errorf("failed to register application: %w", err))
		}
		if asJSONParam {
			params, err := repo.GetExecutionParameters(ctx, appID)
			cobra.CheckErr(err)
			application.ExecutionParameters.SnapshotGapInputs = params.SnapshotGapInputs
		}
		if verboseParam || !asJSONParam {
			fmt.Fprint(os.Stderr, "success\n")
		}

		if verboseParam || !asJSONParam {
			if applicationName != "" || verboseParam {
				fmt.Fprintln(os.Stderr, "\tapplication name:          ", applicationName)
			}
			if templateURI != "" || verboseParam {
				fmt.Fprintln(os.Stderr, "\tapplication path:          ", templateURI)
			}
			if registration.WithExecutionParameters {
				fmt.Fprintln(os.Stderr, "\texecution parameters file: ", executionParametersFileParam)
			}
		}
	} else if verboseParam {
		fmt.Fprint(os.Stderr, "registering...skipped\n")
	}

	if asJSONParam {
		report := struct {
			cli.ApplicationJSON
			Transaction cli.TransactionResult `json:"transaction"`
		}{ApplicationJSON: cli.NewApplicationJSON(application), Transaction: cli.NewTransactionResult(tx, receipt)}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		cobra.CheckErr(encoder.Encode(report))
	} else {
		cobra.CheckErr(cli.WriteTransactionResult(cmd, tx, receipt))
		_, err := fmt.Fprint(cmd.OutOrStdout(), result)
		cobra.CheckErr(err)
	}
}

// parse args + cmd into a self hosted deployment structure
func buildSelfhostedApplicationDeployment(
	ctx context.Context,
	cmd *cobra.Command,
	args []string,
	client *ethclient.Client,
	txOpts *bind.TransactOpts,
) (*ethutil.SelfhostedApplicationDeployment, error) {
	var err error
	request := &ethutil.SelfhostedApplicationDeployment{}

	if !cmd.Flags().Changed("factory") {
		request.FactoryAddress, err = config.GetContractsSelfHostedApplicationFactoryAddress()
	} else {
		request.FactoryAddress, err = parseHexAddress(factoryAddressParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter selfhosted-factory: %w", err)
	}

	if cmd.Flags().Changed("application-owner") {
		return nil, fmt.Errorf("application-owner is not supported for self-hosted deployments; application ownership is renounced")
	}

	if !cmd.Flags().Changed("authority-owner") {
		request.AuthorityOwnerAddress = txOpts.From
	} else {
		request.AuthorityOwnerAddress, err = parseHexAddress(authorityOwnerAddressParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter authority-owner: %w", err)
	}

	if !cmd.Flags().Changed("template-hash") {
		if len(args) >= 2 { //nolint:mnd // args[1] is mandatory if `template-hash` was absent
			request.TemplateHash, err = util.ReadRootHash(args[1])
		} else {
			err = fmt.Errorf("missing argument. One of `template-path` or `template-hash` is required")
		}
	} else {
		request.TemplateHash, err = parseHexHash(applicationTemplateHashParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter template-hash: %w", err)
	}

	request.InputBoxAddress, request.IInputBoxBlock, err = deploymentInputBox(ctx, client)
	if err != nil {
		return nil, err
	}

	request.Salt, err = ethutil.ParseSalt(saltParam)
	if err != nil {
		return nil, fmt.Errorf("error on parameter salt: %w", err)
	}

	request.WithdrawalConfig, err = parseWithdrawalConfig(withdrawalConfigParam, withdrawalConfigFileParam)
	if err != nil {
		return nil, err
	}

	request.EpochLength = epochLengthParam
	request.ClaimStagingPeriod = claimStagingPeriodParam
	request.Verbose = verboseParam
	return request, nil
}

func buildApplicationOnlyDeployment(
	ctx context.Context,
	cmd *cobra.Command,
	args []string,
	client *ethclient.Client,
	txOpts *bind.TransactOpts,
) (
	*ethutil.ApplicationDeployment,
	error,
) {
	request := &ethutil.ApplicationDeployment{}
	var err error

	if !cmd.Flags().Changed("factory") {
		request.FactoryAddress, err = config.GetContractsApplicationFactoryAddress()
	} else {
		request.FactoryAddress, err = parseHexAddress(factoryAddressParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter factory: %w", err)
	}

	if !cmd.Flags().Changed("template-hash") {
		if len(args) >= 2 { //nolint:mnd // args[1] is mandatory if `template-hash` was absent
			request.TemplateHash, err = util.ReadRootHash(args[1])
		} else {
			err = fmt.Errorf("missing argument. One of `template-path` or `template-hash` is required")
		}
	} else {
		request.TemplateHash, err = parseHexHash(applicationTemplateHashParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter template-hash: %w", err)
	}

	if !cmd.Flags().Changed("application-owner") {
		request.OwnerAddress = txOpts.From
	} else {
		request.OwnerAddress, err = parseHexAddress(applicationOwnerAddressParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter application-owner: %w", err)
	}

	request.InputBoxAddress, request.IInputBoxBlock, err = deploymentInputBox(ctx, client)
	if err != nil {
		return nil, err
	}

	request.Salt, err = ethutil.ParseSalt(saltParam)
	if err != nil {
		return nil, fmt.Errorf("error on parameter salt: %w", err)
	}

	request.WithdrawalConfig, err = parseWithdrawalConfig(withdrawalConfigParam, withdrawalConfigFileParam)
	if err != nil {
		return nil, err
	}

	request.Verbose = verboseParam

	var consensusType model.Consensus
	request.Consensus, request.EpochLength, request.ClaimStagingPeriod, consensusType, err =
		customConsensus(ctx, client, applicationConsensusAddressParam)
	if err != nil {
		return nil, fmt.Errorf("error on parameter consensus: %w", err)
	}
	request.ConsensusType = consensusType.String()

	return request, nil
}

// applyDeploymentResult fills the persisted application fields from the deployment
// result. The consensus type always comes from the deployment variant: the
// self-hosted factory creates an Authority, a --prt deployment creates a Dave
// consensus, and an --consensus deployment carries the type detected before the
// broadcast. There is deliberately no default type.
func applyDeploymentResult(
	application *model.Application,
	result ethutil.IApplicationDeploymentResult,
) error {
	switch res := result.(type) {
	case *ethutil.SelfhostedApplicationDeploymentResult:
		application.IApplicationAddress = res.ApplicationAddress
		application.IConsensusAddress = res.AuthorityAddress
		application.IInputBoxAddress = res.Deployment.InputBoxAddress
		application.TemplateHash = res.Deployment.TemplateHash
		application.EpochLength = res.Deployment.EpochLength
		application.ClaimStagingPeriod = res.Deployment.ClaimStagingPeriod
		application.IInputBoxBlock = res.Deployment.IInputBoxBlock
		application.ConsensusType = model.Consensus_Authority
		application.WithdrawalConfig = model.WithdrawalConfig(res.Deployment.WithdrawalConfig)

	case *ethutil.ApplicationDeploymentResult:
		application.IApplicationAddress = res.ApplicationAddress
		application.IConsensusAddress = res.Deployment.Consensus
		application.IInputBoxAddress = res.Deployment.InputBoxAddress
		application.TemplateHash = res.Deployment.TemplateHash
		application.EpochLength = res.Deployment.EpochLength
		application.ClaimStagingPeriod = res.Deployment.ClaimStagingPeriod
		application.IInputBoxBlock = res.Deployment.IInputBoxBlock
		if res.Deployment.ConsensusType == "" {
			// Never fall back to Authority: an empty type means the detection result
			// was lost, and storing Authority would select the wrong claim path.
			return errors.New("consensus type of the deployed application was not detected")
		}
		application.ConsensusType = model.Consensus(res.Deployment.ConsensusType)
		application.WithdrawalConfig = model.WithdrawalConfig(res.Deployment.WithdrawalConfig)

	case *ethutil.PRTApplicationDeploymentResult:
		application.IApplicationAddress = res.ApplicationAddress
		application.IConsensusAddress = res.DaveConsensusAddress
		application.IInputBoxAddress = res.InputBoxAddress
		application.TemplateHash = res.Deployment.TemplateHash
		application.EpochLength = res.Deployment.EpochLength
		application.ClaimStagingPeriod = res.Deployment.ClaimStagingPeriod
		application.IInputBoxBlock = res.IInputBoxBlock
		application.ConsensusType = model.Consensus_PRT
		application.WithdrawalConfig = model.WithdrawalConfig(res.Deployment.WithdrawalConfig)
	default:
		panic("unimplemented deployment type\n")
	}
	return nil
}

func deploymentInputBox(ctx context.Context, client *ethclient.Client) (common.Address, uint64, error) {
	inputBoxAddress, err := config.GetContractsInputBoxAddress()
	if err != nil {
		return common.Address{}, 0, fmt.Errorf("failed to get input box address: %w", err)
	}

	code, err := client.CodeAt(ctx, inputBoxAddress, nil)
	if err != nil {
		return common.Address{}, 0, fmt.Errorf("failed to probe input box address for contract: %w", err)
	}
	if len(code) == 0 {
		return common.Address{}, 0, fmt.Errorf("input box address has no code: %v", inputBoxAddress)
	}

	inputBoxBlock, err := ethutil.GetInputBoxDeploymentBlock(ctx, client, inputBoxAddress)
	if err != nil {
		return common.Address{}, 0, fmt.Errorf("failed to get input box deployment block: %w", err)
	}
	if !inputBoxBlock.IsUint64() {
		return common.Address{}, 0, fmt.Errorf("input box deployment block does not fit uint64: %v", inputBoxBlock)
	}
	return inputBoxAddress, inputBoxBlock.Uint64(), nil
}

func buildPrtApplicationDeployment(
	cmd *cobra.Command,
	args []string,
) (
	*ethutil.PRTApplicationDeployment,
	error,
) {
	var err error
	request := &ethutil.PRTApplicationDeployment{}
	request.SentryManager, request.Sentries, err = parsePRTSentryConfig(cmd)
	if err != nil {
		return nil, err
	}
	if !cmd.Flags().Changed("prt-factory") {
		request.FactoryAddress, err = config.GetContractsDaveAppFactoryAddress()
	} else {
		request.FactoryAddress, err = parseHexAddress(prtFactoryAddressParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter factory: %w", err)
	}

	if !cmd.Flags().Changed("template-hash") {
		if len(args) >= 2 { //nolint:mnd // args[1] is mandatory if `template-hash` was absent
			request.TemplateHash, err = util.ReadRootHash(args[1])
		} else {
			err = fmt.Errorf("missing argument. One of `template-path` or `template-hash` is required")
		}
	} else {
		request.TemplateHash, err = parseHexHash(applicationTemplateHashParam)
	}
	if err != nil {
		return nil, fmt.Errorf("error on parameter template-hash: %w", err)
	}

	request.Salt, err = ethutil.ParseSalt(saltParam)
	if err != nil {
		return nil, fmt.Errorf("error on parameter salt: %w", err)
	}

	request.WithdrawalConfig, err = parseWithdrawalConfig(withdrawalConfigParam, withdrawalConfigFileParam)
	if err != nil {
		return nil, err
	}

	request.ClaimStagingPeriod = claimStagingPeriodParam
	request.Verbose = verboseParam
	return request, nil
}

func parseHexHash(hash string) (common.Hash, error) {
	out := common.Hash{}
	return out, out.UnmarshalText([]byte(hash))
}

func customConsensus(
	ctx context.Context, client *ethclient.Client, consensusString string,
) (common.Address, uint64, uint64, model.Consensus, error) {
	consensusAddress, err := parseHexAddress(consensusString)
	if err != nil {
		return common.Address{}, 0, 0, "", err
	}

	callOpts := &bind.CallOpts{Context: ctx}
	detected, version, err := cli.DetectConsensusType(ctx, client, consensusAddress)
	if err != nil {
		return common.Address{}, 0, 0, "", err
	}
	if detected == ethutil.ConsensusPRT {
		return common.Address{}, 0, 0, "", errors.New(
			"PRT (Dave) consensus; use --prt to deploy a new PRT application (without --consensus)")
	}
	if detected == ethutil.ConsensusQuorum {
		if err := cli.ValidateQuorumConsensus(ctx, client, consensusAddress); err != nil {
			return common.Address{}, 0, 0, "", err
		}
	}
	if err := ethutil.ValidateConsensusVersion(detected, version); err != nil {
		return common.Address{}, 0, 0, "", fmt.Errorf("consensus %s: %w", consensusAddress, err)
	}

	consensusCaller, err := iconsensus.NewIConsensusCaller(consensusAddress, client)
	if err != nil {
		return common.Address{}, 0, 0, "", fmt.Errorf(
			"consensus %s: bind IConsensus: %w", consensusAddress, err)
	}

	epochLengthBig, err := consensusCaller.GetEpochLength(callOpts)
	if err != nil {
		return common.Address{}, 0, 0, "", fmt.Errorf("failed to retrieve consensus epoch length: %w", err)
	}

	claimStagingPeriodBig, err := consensusCaller.GetClaimStagingPeriod(callOpts)
	if err != nil {
		return common.Address{}, 0, 0, "", fmt.Errorf("failed to retrieve consensus claim staging period: %w", err)
	}

	return consensusAddress, epochLengthBig.Uint64(), claimStagingPeriodBig.Uint64(), detected.ToModel(), nil
}

const uncheckedPRTTable = "The tournament table was not checked. app register checks it."

func checkPRTDeploymentTable(ctx context.Context, cmd *cobra.Command, client bind.ContractCaller,
	app *model.Application, receipt *types.Receipt, register bool,
) error {
	if !app.IsDaveConsensus() {
		return nil
	}
	if receipt == nil {
		cmd.PrintErrln(uncheckedPRTTable)
		return nil
	}
	step, err := ethutil.ReadPRTRootLog2Step(ctx, client, app.IConsensusAddress, receipt.BlockHash)
	return reportPRTDeploymentTable(cmd, app, receipt.TxHash, register, step, err)
}

func reportPRTDeploymentTable(cmd *cobra.Command, app *model.Application, hash common.Hash, register bool, step uint64, err error) error {
	if register {
		if err != nil {
			return fmt.Errorf("cannot register application %s with Dave consensus %s deployed by transaction %s: %w",
				app.IApplicationAddress, app.IConsensusAddress, hash, err)
		}
		app.PRTRootLog2Step = &step
		return nil
	}
	switch {
	case errors.Is(err, ethutil.ErrUnsupportedPRTTournamentTable):
		cmd.PrintErrf("%v. app register will refuse it.\n", err)
	case err != nil:
		cmd.PrintErrln(uncheckedPRTTable)
		cmd.PrintErrf("Table read failed: %v\n", err)
	default:
		cmd.PrintErrf("The tournament table is supported. Root log2step: %d.\n", step)
	}
	return nil
}
