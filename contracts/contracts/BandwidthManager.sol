// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {StakeVault} from "./StakeVault.sol";
contract BandwidthManager is LinkisUpgradeable {
    bytes32 public constant STAKE_OBSERVER_ROLE = keccak256("STAKE_OBSERVER_ROLE");
    address private constant CANCELLED_RESERVATION = address(1);
    StakeVault public stakeVault;

    struct Reservation {
        address account;
        uint256 units;
        bool active;
    }

    // A request-scoped reservation ID makes Gateway retry and crash recovery
    // idempotent.  A released ID is a tombstone and can never consume credits
    // again, even when an old outbox item is delivered after completion.
    mapping(bytes32 => Reservation) public reservations;

    event BandwidthReserved(bytes32 indexed reservationId, address indexed account, uint256 units);
    event BandwidthReleased(bytes32 indexed reservationId, address indexed account, uint256 units);
    function initialize(address admin,address upgrader,address pauser,address observer,StakeVault vault) external initializer {
        __Linkis_init(admin,upgrader,pauser); require(observer!=address(0)&&address(vault)!=address(0),"zero address");
        _grantRole(STAKE_OBSERVER_ROLE,observer); stakeVault=vault;
    }
    function available(address account) external view returns(uint256){return stakeVault.availableBandwidth(account);}
    function authorizedObserver(address account) external view returns(bool){return hasRole(STAKE_OBSERVER_ROLE,account);}

    function reserve(bytes32 reservationId,address account,uint256 units) external onlyRole(STAKE_OBSERVER_ROLE) whenNotPaused {
        require(
            reservationId != bytes32(0) &&
            account != address(0) &&
            account != CANCELLED_RESERVATION &&
            units != 0,
            "invalid reservation"
        );
        Reservation storage existing=reservations[reservationId];
        if(existing.account != address(0)) {
            require(existing.account == account && existing.units == units,"reservation conflict");
            require(existing.active,"reservation closed");
            return;
        }
        reservations[reservationId]=Reservation(account,units,true);
        // Effects precede the trusted vault call; a revert rolls both writes
        // back atomically and an upgraded vault cannot re-enter an open ID.
        stakeVault.reserve(account,units);
        emit BandwidthReserved(reservationId,account,units);
    }

    function release(bytes32 reservationId) external onlyRole(STAKE_OBSERVER_ROLE) whenNotPaused {
        require(reservationId != bytes32(0),"invalid reservation");
        Reservation storage existing=reservations[reservationId];
        // An unknown ID becomes a closed tombstone. This is the durable fence
        // for a response-lost reserve transaction: EVM nonce ordering ensures
        // either the reserve lands first and is released, or it can never land.
        if(existing.account == address(0)) {
            reservations[reservationId]=Reservation(CANCELLED_RESERVATION,0,false);
            emit BandwidthReleased(reservationId,CANCELLED_RESERVATION,0);
            return;
        }
        if(!existing.active) { return; }
        existing.active=false;
        stakeVault.release(existing.account,existing.units);
        emit BandwidthReleased(reservationId,existing.account,existing.units);
    }
}
