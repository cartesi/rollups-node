// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

pragma solidity 0.8.30;

// This fixture implements the ABI of ITournamentParametersProvider.
// The table comes from the constructor so tests can use the same bytecode.
contract TestTournamentParametersProvider {
    struct TournamentParameters {
        uint64 levels;
        uint64 log2step;
        uint64 height;
        uint64 responseBudget;
        uint64 commitmentBudget;
        uint64 maxAllowance;
    }

    TournamentParameters[] private table;

    constructor(TournamentParameters[] memory rows) {
        for (uint256 i; i < rows.length; ++i) {
            table.push(rows[i]);
        }
    }

    function tournamentParameters(uint64 level) external view returns (TournamentParameters memory) {
        return table[level];
    }
}
