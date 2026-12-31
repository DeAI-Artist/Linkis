#![no_std]
//! XLM staked on Stellar for bandwidth on Linkis.
//!
//! Whoever stakes names the Linkis account that is to have the bandwidth. The
//! layer one reads this contract: every change of what stands behind an
//! account is an entry in a journal, numbered from 1, and its seats go through
//! the journal in order. Nothing here waits for the layer one, and nothing it
//! does can move what is staked.
//!
//! There is no owner and no upgrade. Other terms are another contract, which
//! the seats would have to vote for.

use soroban_sdk::{
    contract, contracterror, contractevent, contractimpl, contracttype, token,
    Address, BytesN, Env,
};

const DAY: u32 = 17_280; // ledgers of five seconds
/// How long a journal entry stays readable. The seats need it for a minute.
const ENTRY_KEPT: u32 = 90 * DAY;

#[contracttype]
#[derive(Clone)]
pub enum Key {
    Terms,
    /// How many entries the journal has.
    Entries,
    Entry(u64),
    Position(Address),
    Total(BytesN<20>),
}

#[contracttype]
#[derive(Clone, Debug, PartialEq)]
pub struct Terms {
    pub token: Address,
    /// The least that one stake may add. It keeps the journal from being
    /// filled for nothing.
    pub least: i128,
    /// How many seconds a stake stays, counted from the last addition to it.
    pub lock: u64,
}

/// What one Stellar address has staked.
#[contracttype]
#[derive(Clone, Debug, PartialEq)]
pub struct Position {
    /// The Linkis account that has the bandwidth: an EVM address.
    pub account: BytesN<20>,
    pub amount: i128,
    /// When it may be withdrawn, in unix seconds.
    pub until: u64,
}

/// What stands behind an account after a change.
#[contracttype]
#[derive(Clone, Debug, PartialEq)]
pub struct Entry {
    pub account: BytesN<20>,
    pub total: i128,
}

#[contractevent]
pub struct Staked {
    #[topic]
    pub from: Address,
    #[topic]
    pub account: BytesN<20>,
    pub amount: i128,
    pub until: u64,
}

#[contractevent]
pub struct Withdrawn {
    #[topic]
    pub from: Address,
    #[topic]
    pub account: BytesN<20>,
    pub amount: i128,
}

#[contracterror]
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Error {
    /// The terms make no sense.
    Terms = 1,
    /// Less than the least that may be staked.
    TooLittle = 2,
    /// This address already stakes for another account.
    OtherAccount = 3,
    /// This address has nothing staked.
    Nothing = 4,
    /// The stake is still locked.
    Locked = 5,
}

#[contract]
pub struct Stake;

#[contractimpl]
impl Stake {
    pub fn __constructor(env: Env, token: Address, least: i128, lock: u64) -> Result<(), Error> {
        if least <= 0 || lock == 0 || lock > 90 * 86_400 {
            return Err(Error::Terms);
        }
        env.storage().instance().set(&Key::Terms, &Terms { token, least, lock });
        Ok(())
    }

    /// Stakes `amount` stroops of `from`'s for a Linkis account, or adds them
    /// to what `from` has staked for it. All of it is then locked anew.
    pub fn stake(
        env: Env,
        from: Address,
        account: BytesN<20>,
        amount: i128,
    ) -> Result<Position, Error> {
        from.require_auth();
        let terms = Self::terms(env.clone());
        if amount < terms.least {
            return Err(Error::TooLittle);
        }
        let key = Key::Position(from.clone());
        let held: Option<Position> = env.storage().persistent().get(&key);
        let before = match held {
            Some(position) if position.account != account => return Err(Error::OtherAccount),
            Some(position) => position.amount,
            None => 0,
        };
        let position = Position {
            account: account.clone(),
            amount: before + amount,
            until: env.ledger().timestamp() + terms.lock,
        };
        keep(&env, &key, &position);
        record(&env, &account, amount);
        token::TokenClient::new(&env, &terms.token).transfer(
            &from,
            &env.current_contract_address(),
            &amount,
        );
        Staked { from, account, amount, until: position.until }.publish(&env);
        Ok(position)
    }

    /// Pays all that `from` has staked back to it, once the lock is over.
    pub fn withdraw(env: Env, from: Address) -> Result<i128, Error> {
        from.require_auth();
        let terms = Self::terms(env.clone());
        let key = Key::Position(from.clone());
        let position: Position = env.storage().persistent().get(&key).ok_or(Error::Nothing)?;
        if env.ledger().timestamp() < position.until {
            return Err(Error::Locked);
        }
        env.storage().persistent().remove(&key);
        record(&env, &position.account, -position.amount);
        token::TokenClient::new(&env, &terms.token).transfer(
            &env.current_contract_address(),
            &from,
            &position.amount,
        );
        Withdrawn { from, account: position.account, amount: position.amount }.publish(&env);
        Ok(position.amount)
    }

    pub fn terms(env: Env) -> Terms {
        env.storage().instance().get(&Key::Terms).unwrap()
    }

    pub fn position(env: Env, from: Address) -> Option<Position> {
        env.storage().persistent().get(&Key::Position(from))
    }

    /// What all who stake for an account have staked for it.
    pub fn total(env: Env, account: BytesN<20>) -> i128 {
        env.storage().persistent().get(&Key::Total(account)).unwrap_or(0)
    }

    pub fn entries(env: Env) -> u64 {
        env.storage().persistent().get(&Key::Entries).unwrap_or(0)
    }

    pub fn entry(env: Env, number: u64) -> Option<Entry> {
        env.storage().persistent().get(&Key::Entry(number))
    }
}

/// Changes what stands behind an account, and writes it into the journal.
fn record(env: &Env, account: &BytesN<20>, change: i128) {
    let total = Stake::total(env.clone(), account.clone()) + change;
    let key = Key::Total(account.clone());
    if total == 0 {
        env.storage().persistent().remove(&key);
    } else {
        keep(env, &key, &total);
    }
    let number = Stake::entries(env.clone()) + 1;
    keep(env, &Key::Entries, &number);
    let entry = Key::Entry(number);
    env.storage().persistent().set(&entry, &Entry { account: account.clone(), total });
    env.storage().persistent().extend_ttl(&entry, ENTRY_KEPT, ENTRY_KEPT);
    let most = env.storage().max_ttl();
    env.storage().instance().extend_ttl(most / 2, most);
}

/// Stores a value for as long as the network lets it be stored.
fn keep<V: soroban_sdk::IntoVal<Env, soroban_sdk::Val>>(env: &Env, key: &Key, value: &V) {
    let most = env.storage().max_ttl();
    env.storage().persistent().set(key, value);
    env.storage().persistent().extend_ttl(key, most / 2, most);
}

#[cfg(test)]
mod test;
