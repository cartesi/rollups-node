// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)
pragma solidity ^0.8.30;

// The structs and interfaces below copy the parts of Cartesi Rollups Contracts
// 3.0.0-beta.1 that Redeployer uses.

struct WithdrawalConfig {
    address guardian;
    uint8 log2LeavesPerAccount;
    uint8 log2MaxNumOfAccounts;
    uint64 accountsDriveStartIndex;
    address withdrawalOutputBuilder;
}

struct OutputValidityProof {
    uint64 outputIndex;
    bytes32[] outputHashesSiblings;
}

interface IApplicationFactoryForRedeployer {
    function newApplication(
        address outputsMerkleRootValidator,
        address appOwner,
        bytes32 templateHash,
        address inputBox,
        WithdrawalConfig calldata withdrawalConfig,
        bytes32 salt
    ) external returns (address appContract);
}

interface IApplicationForRedeployer {
    function executeOutput(bytes calldata output, OutputValidityProof calldata proof) external;

    function migrateToOutputsMerkleRootValidator(address newOutputsMerkleRootValidator) external;
}

interface IInputBoxForRedeployer {
    function addInput(address appContract, bytes calldata payload) external returns (bytes32);
}

interface IOutputsForRedeployer {
    function DelegateCallVoucher(address destination, bytes calldata payload) external;
}

interface IDestroyerForRedeployer {
    function destroy(address payable beneficiary) external;
}

/// @notice Makes the InputBox hold an input of an application address in a block
/// before the deployment block that the application at that address reports.
/// The application factory derives the address from the salt and the constructor
/// arguments only. Thus a second creation with the same arguments, after the first
/// application is destroyed, gives the same address.
contract Redeployer {
    /// @dev CanonicalMachine.LOG2_MAX_OUTPUTS: the number of siblings in an output proof.
    uint256 constant LOG2_MAX_OUTPUTS = 63;

    /// @notice Redeployer is the outputs validator of the application that it
    /// creates. It accepts each root, so the application executes the voucher that
    /// destroys it without a claim.
    function isOutputsMerkleRootValid(address, bytes32) external pure returns (bool) {
        return true;
    }

    /// @notice Creates the application, adds one input for it and destroys it, in
    /// one transaction. The destroyer must have code.
    function createInputDestroy(
        address factory,
        address inputBox,
        bytes32 templateHash,
        WithdrawalConfig calldata withdrawalConfig,
        bytes32 salt,
        bytes calldata payload,
        address destroyer
    ) external returns (address appContract) {
        appContract = IApplicationFactoryForRedeployer(factory)
            .newApplication(address(this), address(this), templateHash, inputBox, withdrawalConfig, salt);
        IInputBoxForRedeployer(inputBox).addInput(appContract, payload);
        bytes memory output = abi.encodeCall(
            IOutputsForRedeployer.DelegateCallVoucher,
            (destroyer, abi.encodeCall(IDestroyerForRedeployer.destroy, (payable(msg.sender))))
        );
        OutputValidityProof memory proof =
            OutputValidityProof({outputIndex: 0, outputHashesSiblings: new bytes32[](LOG2_MAX_OUTPUTS)});
        IApplicationForRedeployer(appContract).executeOutput(output, proof);
    }

    /// @notice Creates the application again with the arguments and the salt of
    /// createInputDestroy, and gives it its consensus. The application permits
    /// this change only in its deployment block.
    function recreate(
        address factory,
        address inputBox,
        bytes32 templateHash,
        WithdrawalConfig calldata withdrawalConfig,
        bytes32 salt,
        address consensus
    ) external returns (address appContract) {
        appContract = IApplicationFactoryForRedeployer(factory)
            .newApplication(address(this), address(this), templateHash, inputBox, withdrawalConfig, salt);
        IApplicationForRedeployer(appContract).migrateToOutputsMerkleRootValidator(consensus);
    }
}
