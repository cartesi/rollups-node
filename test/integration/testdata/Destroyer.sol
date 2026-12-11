// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)
pragma solidity ^0.8.30;

/// @notice The target of a delegate call voucher that removes the contract that
/// makes the delegate call. Under EIP-6780, SELFDESTRUCT removes an account only
/// in the transaction that created it.
contract Destroyer {
    function destroy(address payable beneficiary) external {
        selfdestruct(beneficiary);
    }
}
