extern crate std;

use super::*;
use soroban_sdk::testutils::{Address as _, Ledger as _, MockAuth, MockAuthInvoke};
use soroban_sdk::{Env, IntoVal};

const XLM: i128 = 10_000_000;
const WEEK: u64 = 7 * 86_400;

struct Stand {
    env: Env,
    stake: StakeClient<'static>,
    token: token::TokenClient<'static>,
    alice: Address,
    bob: Address,
}

fn stand() -> Stand {
    let env = Env::default();
    env.mock_all_auths();
    env.ledger().set_timestamp(1_800_000_000);
    let asset = env.register_stellar_asset_contract_v2(Address::generate(&env)).address();
    let (alice, bob) = (Address::generate(&env), Address::generate(&env));
    for one in [&alice, &bob] {
        token::StellarAssetClient::new(&env, &asset).mint(one, &(1_000 * XLM));
    }
    let id = env.register(Stake, (asset.clone(), 100 * XLM, WEEK));
    let (stake, token) = (StakeClient::new(&env, &id), token::TokenClient::new(&env, &asset));
    Stand { env, stake, token, alice, bob }
}

fn account(env: &Env, of: u8) -> BytesN<20> {
    BytesN::from_array(env, &[of; 20])
}

fn later(env: &Env, seconds: u64) {
    env.ledger().set_timestamp(env.ledger().timestamp() + seconds);
}

#[test]
fn every_change_is_in_the_journal() {
    let Stand { env, stake, token, alice, bob } = stand();
    let one = account(&env, 1);
    let two = account(&env, 2);
    assert_eq!((stake.entries(), stake.entry(&1), stake.total(&one)), (0, None, 0));

    let held = stake.stake(&alice, &one, &(100 * XLM));
    assert_eq!(held, Position { account: one.clone(), amount: 100 * XLM, until: 1_800_000_000 + WEEK });
    stake.stake(&bob, &one, &(150 * XLM));
    later(&env, WEEK);
    stake.stake(&bob, &one, &(100 * XLM));
    assert_eq!(stake.withdraw(&alice), 100 * XLM);
    stake.stake(&alice, &two, &(300 * XLM));

    let journal: std::vec::Vec<_> = (1..=stake.entries()).map(|n| stake.entry(&n).unwrap()).collect();
    let said: std::vec::Vec<_> = journal.iter().map(|e| (e.account.clone(), e.total / XLM)).collect();
    assert_eq!(said, [(one.clone(), 100), (one.clone(), 250), (one.clone(), 350), (one.clone(), 250), (two.clone(), 300)]);
    assert_eq!((stake.total(&one), stake.total(&two)), (250 * XLM, 300 * XLM));
    assert_eq!(token.balance(&stake.address), 550 * XLM);
    assert_eq!((token.balance(&alice), token.balance(&bob)), (700 * XLM, 750 * XLM));
}

#[test]
fn adding_locks_all_of_it_again() {
    let Stand { env, stake, token, alice, .. } = stand();
    let one = account(&env, 1);
    stake.stake(&alice, &one, &(100 * XLM));
    later(&env, WEEK - 1);
    assert_eq!(stake.try_withdraw(&alice), Err(Ok(Error::Locked)));
    stake.stake(&alice, &one, &(100 * XLM));
    later(&env, WEEK - 1);
    assert_eq!(stake.try_withdraw(&alice), Err(Ok(Error::Locked)));
    later(&env, 1);
    assert_eq!(stake.withdraw(&alice), 200 * XLM);
    assert_eq!((stake.position(&alice), stake.total(&one), token.balance(&alice)), (None, 0, 1_000 * XLM));
    assert_eq!(stake.entry(&3), Some(Entry { account: one, total: 0 }));
    assert_eq!(stake.try_withdraw(&alice), Err(Ok(Error::Nothing)));
}

#[test]
fn what_is_refused_changes_nothing() {
    let Stand { env, stake, token, alice, .. } = stand();
    let one = account(&env, 1);
    for amount in [i128::MIN, -100 * XLM, 0, 100 * XLM - 1] {
        assert_eq!(stake.try_stake(&alice, &one, &amount), Err(Ok(Error::TooLittle)));
    }
    assert!(stake.try_stake(&alice, &one, &(1_001 * XLM)).is_err()); // more than alice has
    assert_eq!((stake.entries(), stake.position(&alice)), (0, None));
    stake.stake(&alice, &one, &(100 * XLM));
    assert_eq!(stake.try_stake(&alice, &account(&env, 2), &(100 * XLM)), Err(Ok(Error::OtherAccount)));
    assert!(stake.try_stake(&alice, &one, &i128::MAX).is_err());
    assert_eq!((stake.entries(), stake.total(&one), token.balance(&stake.address)), (1, 100 * XLM, 100 * XLM));
}

#[test]
fn only_its_owner_moves_a_stake() {
    let Stand { env, stake, alice, bob, .. } = stand();
    let one = account(&env, 1);
    stake.stake(&alice, &one, &(100 * XLM));
    later(&env, WEEK);
    let by_bob = |name: &'static str, args: soroban_sdk::Vec<soroban_sdk::Val>| {
        env.mock_auths(&[MockAuth {
            address: &bob,
            invoke: &MockAuthInvoke { contract: &stake.address, fn_name: name, args, sub_invokes: &[] },
        }]);
    };
    by_bob("withdraw", (&alice,).into_val(&env));
    assert!(stake.try_withdraw(&alice).is_err());
    by_bob("stake", (&alice, &one, 100 * XLM).into_val(&env));
    assert!(stake.try_stake(&alice, &one, &(100 * XLM)).is_err());
    assert_eq!(stake.total(&one), 100 * XLM);
}

#[test]
#[should_panic]
fn a_lock_of_nothing_is_no_contract() {
    let env = Env::default();
    env.register(Stake, (Address::generate(&env), 1i128, 0u64));
}
